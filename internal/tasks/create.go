package tasks

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/audit"
	"familyhub/internal/czech"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const (
	maxInstructionRunes = 4000
	maxKeyRunes         = 200
)

// may reports whether the caller may use a task tool at all. Voice, child and
// service profiles never see tasks.
func may(id *domain.Identity, tool string) bool {
	return id != nil && id.Principal.Profile == domain.ProfileAdult && id.CanUseTool(tool)
}

func validText(s string, max int) bool {
	n := utf8.RuneCountInString(s)
	return n >= 1 && n <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func (s *Service) Create(ctx context.Context, id *domain.Identity, in domain.TaskInput) (domain.Task, bool, error) {
	var none domain.Task
	if !may(id, domain.ToolTaskCreate) {
		return none, false, domain.ErrForbidden
	}
	typ, ok := s.types()[in.Type]
	if !ok {
		return none, false, domain.ErrInvalid.WithMessage(i18n.T("Neznámý typ úkolu."))
	}
	if strings.TrimSpace(in.Instruction) == "" || !validText(in.Instruction, maxInstructionRunes) {
		return none, false, domain.ErrInvalid.WithMessage(i18n.T("Zadání musí mít 1 až 4000 znaků."))
	}
	if typ.Name == domain.TaskWorkInvoices {
		if !id.CanReadWork() {
			return none, false, domain.ErrForbidden
		}
		if _, err := time.Parse("2006-01-02", in.Instruction); err != nil {
			return none, false, domain.ErrInvalid.WithMessage(i18n.T("Zadáním je datum ve tvaru RRRR-MM-DD."))
		}
	}
	if !validText(in.IdempotencyKey, maxKeyRunes) {
		return none, false, domain.ErrInvalid.WithMessage(i18n.T("Klíč idempotency_key musí mít 1 až 200 znaků."))
	}
	access, err := id.ResolveSpace(in.Space)
	if err != nil {
		return none, false, err
	}
	// The company role is read-only, and so is the only thing it can order.
	if !access.CanWrite() && typ.Name != domain.TaskWorkInvoices {
		return none, false, domain.ErrForbidden
	}
	if !slices.Contains(typ.Spaces, access.Space.Kind) {
		return none, false, domain.ErrInvalid.WithMessage(i18n.T("Tento typ úkolu v daném prostoru založit nelze."))
	}
	if !typ.NeedsProject && in.Project != "" {
		return none, false, domain.ErrInvalid.WithMessage(i18n.T("Tento typ úkolu nepřijímá projekt."))
	}
	var wantDeadline string
	if in.Deadline != nil {
		wantDeadline = in.Deadline.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	}
	sum := sha256.Sum256(mustJSON([]string{typ.Name, access.Space.ID, in.Instruction, in.Project, wantDeadline}))

	target := typ.Queue
	if typ.NeedsProject {
		target = in.Project
	}

	var taskID string
	created := false
	err = s.tx(ctx, func(tx pgx.Tx) error {
		now, err := dbNow(ctx, tx)
		if err != nil {
			return err
		}
		deadline := now.Add(typ.Timeout)
		if in.Deadline != nil {
			deadline = *in.Deadline
		}
		err = tx.QueryRow(ctx, `INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,project,search,
				demo,idempotency_key,request_hash,deadline,correlation_id,created_at,updated_at,words)
			VALUES($1,$2,$3,$4,$5,$6,$7,array_to_tsvector($8::text[]),$9,$10,$11,$12,$13,$14,$14,$15)
			ON CONFLICT (requester_id,idempotency_key) DO NOTHING RETURNING id`,
			access.Space.ID, id.Principal.ID, typ.Name, typ.Queue, target, in.Instruction, in.Project,
			czech.Vector(in.Instruction), s.demo, in.IdempotencyKey, sum[:], deadline,
			domain.CorrelationFrom(ctx), now, czech.Index(in.Instruction)).Scan(&taskID)
		if errors.Is(err, pgx.ErrNoRows) {
			// Someone (possibly a concurrent twin) already owns the key.
			var hash []byte
			if err := tx.QueryRow(ctx, `SELECT id, request_hash FROM tasks WHERE requester_id=$1 AND idempotency_key=$2`,
				id.Principal.ID, in.IdempotencyKey).Scan(&taskID, &hash); err != nil {
				return err
			}
			if !slices.Equal(hash, sum[:]) {
				return domain.ErrIdempotencyConflict
			}
			return nil
		}
		if err != nil {
			return err
		}
		// Checked only for a new task: a repeat must keep returning the original.
		if in.Deadline != nil && (!deadline.After(now) || deadline.After(now.Add(typ.Timeout))) {
			return domain.ErrInvalid.WithMessage(i18n.T("Termín musí být v budoucnosti a nejvýše za 24 hodin."))
		}
		if typ.NeedsProject {
			var available bool
			if err := tx.QueryRow(ctx, `SELECT
				EXISTS(SELECT 1 FROM project_grants WHERE principal_id=$1 AND project=$3 AND revoked_at IS NULL)
				AND EXISTS(SELECT 1 FROM nodes WHERE revoked_at IS NULL AND $2=ANY(queues) AND $3=ANY(projects))`,
				id.Principal.ID, typ.Queue, in.Project).Scan(&available); err != nil {
				return err
			}
			if !available {
				return errProject
			}
		}
		created = true
		if err := event(ctx, tx, taskID, "", domain.StateQueued, i18n.T("založeno")); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "task.create", "task", taskID, "ok")
	})
	if err != nil {
		return none, false, err
	}
	// load applies visibility, so an original that is no longer visible stays hidden.
	t, err := s.load(ctx, id, taskID)
	if err != nil {
		return none, false, err
	}
	return t, created, nil
}
