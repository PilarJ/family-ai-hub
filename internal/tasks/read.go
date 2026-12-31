package tasks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const ()

var noteManualDeploy = i18n.T("Návrh hotov, NENASAZENO, nasaďte ručně.")

var noteOffline = i18n.T("pracovní uzel je offline")

var noteConsent = i18n.T("čeká na souhlas s cloudem")

// scopes splits the caller's memberships: in private spaces only own tasks are
// visible, elsewhere read access is enough (home: admin and reader).
func scopes(id *domain.Identity) (shared, private []string) {
	shared, private = []string{}, []string{}
	for _, a := range id.Access {
		switch {
		case a.PublishedOnly():
		case a.Space.Kind == domain.SpaceWork && !id.CanReadWork():
		case a.Space.Kind == domain.SpacePrivate:
			private = append(private, a.Space.ID)
		default:
			shared = append(shared, a.Space.ID)
		}
	}
	return shared, private
}

func visible(id *domain.Identity, spaceID, requesterID string) bool {
	shared, private := scopes(id)
	return slices.Contains(shared, spaceID) ||
		(requesterID == id.Principal.ID && slices.Contains(private, spaceID))
}

// $1 = shared space IDs, $2 = private space IDs, $3 = caller.
const visibleSQL = `(t.space_id = ANY($1::uuid[]) OR (t.space_id = ANY($2::uuid[]) AND t.requester_id = $3))`

const selectSQL = `SELECT t.id, t.space_id, s.slug, s.cloud_consent, t.requester_id, p.display_name, t.type, t.queue,
	t.target, t.instruction, t.project, t.state, t.demo, t.idempotency_key, t.attempts, t.deadline, t.lease_until,
	t.created_at, t.started_at, t.updated_at, t.finished_at, t.result, t.error_code, t.error_message,
	coalesce(pr.id::text,''), coalesce(pr.status,''), coalesce(pr.expires_at > clock_timestamp(), false),
	t.project='' OR EXISTS(SELECT 1 FROM project_grants g
		WHERE g.principal_id=$3 AND g.project=t.project AND g.revoked_at IS NULL)
	FROM tasks t
	JOIN spaces s ON s.id = t.space_id
	JOIN principals p ON p.id = t.requester_id
	LEFT JOIN LATERAL (SELECT id, status, expires_at FROM proposals WHERE task_id = t.id
		ORDER BY revision DESC LIMIT 1) pr ON true
	WHERE ` + visibleSQL

type scanned struct {
	domain.Task
	queue, proposalID, proposalStatus string
	consent, proposalLive, projectOK  bool
}

func scanTask(row pgx.CollectableRow) (scanned, error) {
	var t scanned
	var result []byte
	err := row.Scan(&t.ID, &t.SpaceID, &t.Space, &t.consent, &t.RequesterID, &t.RequesterName, &t.Type, &t.queue,
		&t.Target, &t.Instruction, &t.Project, &t.State, &t.Demo, &t.IdempotencyKey, &t.Attempts, &t.Deadline,
		&t.LeaseUntil, &t.CreatedAt, &t.StartedAt, &t.UpdatedAt, &t.FinishedAt, &result, &t.ErrorCode,
		&t.ErrorMessage, &t.proposalID, &t.proposalStatus, &t.proposalLive, &t.projectOK)
	if err == nil && result != nil {
		err = json.Unmarshal(result, &t.Result)
	}
	return t, err
}

func (s *Service) query(ctx context.Context, id *domain.Identity, tail string, args ...any) ([]scanned, error) {
	shared, private := scopes(id)
	rows, err := s.pool.Query(ctx, selectSQL+tail, append([]any{shared, private, id.Principal.ID}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanTask)
}

// present adds what depends on the caller and on the current nodes.
func (s *Service) present(ctx context.Context, id *domain.Identity, list []scanned) ([]domain.Task, error) {
	var nodes []domain.Node
	out := make([]domain.Task, 0, len(list))
	for _, t := range list {
		access, _ := id.RoleIn(t.SpaceID)
		// Without a grant the project's content stays on the server.
		if !t.projectOK {
			t.Result, t.ErrorMessage = nil, ""
		}
		if t.Result != nil && !access.CanWrite() {
			t.Result.Diff = ""
		}
		if access.Role == domain.RoleHomeAdmin && t.State == domain.StateAwaitingApproval &&
			t.proposalStatus == "open" && t.proposalLive && len(s.secret) > 0 {
			t.ApprovalPath = "/approve/" + s.approvalToken(t.proposalID)
		}
		if t.State == domain.StateQueued {
			if nodes == nil {
				var err error
				if nodes, err = s.ListNodes(ctx); err != nil {
					return nil, err
				}
			}
			t.StateNote = queueNote(nodes, t)
		}
		// Every client shows the state note; none may read this as deployed.
		if t.State == domain.StateManualDeploy {
			t.StateNote = noteManualDeploy
			if t.Result != nil {
				t.StateNote += i18n.T(" Důvod: ") + t.Result.ManualDeploy
			}
		}
		out = append(out, t.Task)
	}
	return out, nil
}

func queueNote(nodes []domain.Node, t scanned) string {
	var capable, usable, online bool
	for _, n := range nodes {
		if n.RevokedAt != nil || !slices.Contains(n.Queues, t.queue) || !slices.Contains(n.Operations, domain.OpPropose) ||
			(t.Project != "" && !slices.Contains(n.Projects, t.Project)) {
			continue
		}
		capable = true
		if n.Engine == domain.EngineLocal || t.consent {
			usable = true
			online = online || n.Online
		}
	}
	switch {
	case capable && !usable:
		return noteConsent
	case !online:
		return noteOffline
	}
	return ""
}

// load returns a visible task without the proposal body.
func (s *Service) load(ctx context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	if !uuidRe.MatchString(taskID) {
		return domain.Task{}, domain.ErrNotFound
	}
	list, err := s.query(ctx, id, " AND t.id = $4", taskID)
	if err != nil {
		return domain.Task{}, err
	}
	if len(list) == 0 {
		return domain.Task{}, domain.ErrNotFound
	}
	out, err := s.present(ctx, id, list)
	if err != nil {
		return domain.Task{}, err
	}
	return out[0], nil
}

func (s *Service) Get(ctx context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	if !may(id, domain.ToolTaskGet) {
		return domain.Task{}, domain.ErrNotFound
	}
	return s.withProposal(ctx, id, taskID)
}

func (s *Service) withProposal(ctx context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	t, err := s.load(ctx, id, taskID)
	// An older proposal of a manually deployed task would look like the result.
	if err != nil || !domain.TaskTypeOf(t.Type).NeedsApproval || t.State == domain.StateManualDeploy {
		return t, err
	}
	access, _ := id.RoleIn(t.SpaceID)
	p, err := loadProposal(ctx, s.pool, "task_id=$2 ORDER BY revision DESC LIMIT 1", access.CanWrite(), t.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, nil
	}
	if err != nil {
		return domain.Task{}, err
	}
	t.Proposal = &p
	return t, nil
}

// loadProposal reads files and diff only when full is set.
func loadProposal(ctx context.Context, q querier, where string, full bool, args ...any) (domain.Proposal, error) {
	var p domain.Proposal
	var files, validation []byte
	err := q.QueryRow(ctx, `SELECT id, task_id, revision, base_revision,
		CASE WHEN $1 THEN diff ELSE '' END, CASE WHEN $1 THEN files END,
		fingerprint, summary, validation, status, expires_at, created_at
		FROM proposals WHERE `+where, append([]any{full}, args...)...).Scan(&p.ID, &p.TaskID, &p.Revision,
		&p.BaseRevision, &p.Diff, &files, &p.Fingerprint, &p.Summary, &validation, &p.Status, &p.ExpiresAt, &p.CreatedAt)
	if err != nil {
		return p, err
	}
	if files != nil {
		if err := json.Unmarshal(files, &p.Files); err != nil {
			return p, err
		}
	}
	return p, json.Unmarshal(validation, &p.Validation)
}

// tsquery requires every stem, taking the lexemes verbatim (czech tokens are
// letters and digits only, so quoting needs no escaping).
func tsquery(stems []string) string {
	return "'" + strings.Join(stems, "' & '") + "'"
}

var states = []domain.TaskState{domain.StateQueued, domain.StateRunning, domain.StateValidating,
	domain.StateAwaitingApproval, domain.StateApplying, domain.StateVerified, domain.StateManualDeploy, domain.StateRejected,
	domain.StateFailed, domain.StateCancelled, domain.StateExpired, domain.StateRollbackRequired}

func (s *Service) List(ctx context.Context, id *domain.Identity, q domain.TaskQuery) (domain.TaskPage, error) {
	page := domain.TaskPage{Items: []domain.Task{}}
	if !may(id, domain.ToolTaskList) {
		return page, domain.ErrForbidden
	}
	limit := q.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)

	var tail strings.Builder
	var args []any
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args)+3)
	}
	if q.Space != "" {
		access, err := id.ResolveSpace(q.Space)
		if err != nil {
			return page, err
		}
		tail.WriteString(" AND t.space_id = " + arg(access.Space.ID))
	}
	if q.State != "" {
		if !slices.Contains(states, domain.TaskState(q.State)) {
			return page, domain.ErrInvalid.WithMessage(i18n.T("Neznámý stav úkolu."))
		}
		tail.WriteString(" AND t.state = " + arg(q.State))
	}
	if q.Text != "" {
		tokens := czech.Vector(q.Text)
		if len(tokens) == 0 {
			return page, nil
		}
		tail.WriteString(" AND t.search @@ " + arg(tsquery(tokens)) + "::tsquery")
	}
	if q.Cursor != "" {
		at, last, err := decodeCursor(q.Cursor)
		if err != nil {
			return page, domain.ErrInvalid.WithMessage(i18n.T("Neplatný kurzor."))
		}
		tail.WriteString(" AND (t.created_at, t.id) < (" + arg(at) + ", " + arg(last) + "::uuid)")
	}
	tail.WriteString(" ORDER BY t.created_at DESC, t.id DESC LIMIT " + arg(limit+1))

	list, err := s.query(ctx, id, tail.String(), args...)
	if err != nil {
		return page, err
	}
	if len(list) > limit {
		list = list[:limit]
		last := list[limit-1]
		page.NextCursor = base64.RawURLEncoding.EncodeToString(
			[]byte(strconv.FormatInt(last.CreatedAt.UnixMicro(), 10) + "|" + last.ID))
	}
	page.Items, err = s.present(ctx, id, list)
	return page, err
}

func decodeCursor(c string) (time.Time, string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return time.Time{}, "", err
	}
	micros, last, ok := strings.Cut(string(raw), "|")
	n, err := strconv.ParseInt(micros, 10, 64)
	if !ok || err != nil || !uuidRe.MatchString(last) {
		return time.Time{}, "", domain.ErrInvalid
	}
	return time.UnixMicro(n), last, nil
}

func (s *Service) Events(ctx context.Context, id *domain.Identity, taskID string) ([]domain.TaskEvent, error) {
	if !may(id, domain.ToolTaskGet) {
		return nil, domain.ErrNotFound
	}
	if _, err := s.load(ctx, id, taskID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT at, from_state, to_state, note FROM task_events WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (e domain.TaskEvent, err error) {
		err = r.Scan(&e.At, &e.From, &e.To, &e.Note)
		// Some notes are stored in Czech, as they are searched for.
		e.Note = i18n.T(e.Note)
		return
	})
}

// Cancel is allowed to the requester and to anyone with write access.
func (s *Service) Cancel(ctx context.Context, id *domain.Identity, taskID string) (domain.Task, error) {
	var none domain.Task
	if !may(id, domain.ToolTaskCreate) {
		return none, domain.ErrForbidden
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if !visible(id, t.SpaceID, t.RequesterID) {
			return domain.ErrNotFound
		}
		if access, _ := id.RoleIn(t.SpaceID); t.RequesterID != id.Principal.ID && !access.CanWrite() {
			return domain.ErrForbidden
		}
		if t.State == domain.StateCancelled {
			return nil
		}
		if !domain.CanTransition(t.State, domain.StateCancelled) {
			return domain.ErrStateConflict
		}
		if err := closeProposals(ctx, tx, t.ID, "superseded"); err != nil {
			return err
		}
		if err := transition(ctx, tx, t, domain.StateCancelled, i18n.T("zrušeno uživatelem")); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "task.cancel", "task", t.ID, "ok")
	})
	if err != nil {
		return none, err
	}
	return s.load(ctx, id, taskID)
}
