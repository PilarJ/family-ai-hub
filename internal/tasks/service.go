// Package tasks implements the task queue, change proposals, approvals and
// worker nodes on PostgreSQL.
package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	Pool      *pgxpool.Pool
	SecretKey []byte // signs approval links
	Demo      bool
	// WorkRealm selects the company task types instead of the family ones.
	WorkRealm bool
}

type Service struct {
	pool   *pgxpool.Pool
	secret []byte
	demo   bool
	work   bool
}

var (
	_ domain.Tasks     = (*Service)(nil)
	_ domain.WorkQueue = (*Service)(nil)
	_ domain.NodeAdmin = (*Service)(nil)
)

func New(cfg Config) *Service {
	return &Service{pool: cfg.Pool, secret: cfg.SecretKey, demo: cfg.Demo, work: cfg.WorkRealm}
}

// types is the registry of what this realm may create and hand to workers.
func (s *Service) types() map[string]domain.TaskType {
	if s.work {
		return domain.WorkTaskTypes
	}
	return domain.TaskTypes
}

// Event notes that mark a phase of a task in its history.
const (
// end of the worker's run
// the human decision
// the applier asked to begin

)

var noteCLIFinished = "Claude Code skončil"

var noteCLIStarted = "Claude Code spuštěn"

var noteWriteAllowed = i18n.T("první zápis povolen")

var noteApproved = i18n.T("schváleno, čeká na nasazení")

var noteResultReceived = i18n.T("pracovní uzel odevzdal výsledek")

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// querier is satisfied by both the pool and a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, fn)
}

// dbNow is the database clock. All lease and expiry decisions use it, read
// after the row locks are held.
func dbNow(ctx context.Context, q querier) (now time.Time, err error) {
	err = q.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now)
	return
}

// taskRow is the locked state of one task.
type taskRow struct {
	ID, SpaceID, RequesterID, Type, Target, Instruction, Project string
	State                                                        domain.TaskState
	Demo                                                         bool
	Attempts, ApplyAttempts                                      int
	LeaseID, LeaseNode, LastLease                                string
	LastHash                                                     []byte
	LeaseUntil                                                   *time.Time
	Deadline, CreatedAt                                          time.Time
	StartedAt                                                    *time.Time
	Result                                                       []byte
}

const taskRowSQL = `SELECT id, space_id, requester_id, type, target, instruction, project, state, demo,
	attempts, apply_attempts, coalesce(lease_id::text,''), coalesce(lease_node_id::text,''),
	coalesce(last_lease_id::text,''), last_result_hash, lease_until, deadline, created_at, started_at, result
	FROM tasks WHERE id=$1 FOR UPDATE`

func lockTask(ctx context.Context, tx pgx.Tx, id string) (*taskRow, error) {
	if !uuidRe.MatchString(id) {
		return nil, domain.ErrNotFound
	}
	var t taskRow
	err := tx.QueryRow(ctx, taskRowSQL, id).Scan(&t.ID, &t.SpaceID, &t.RequesterID, &t.Type, &t.Target,
		&t.Instruction, &t.Project, &t.State, &t.Demo, &t.Attempts, &t.ApplyAttempts, &t.LeaseID, &t.LeaseNode,
		&t.LastLease, &t.LastHash, &t.LeaseUntil, &t.Deadline, &t.CreatedAt, &t.StartedAt, &t.Result)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrNotFound
	}
	return &t, err
}

// transition is the only place that changes a task's state.
func transition(ctx context.Context, tx pgx.Tx, t *taskRow, to domain.TaskState, note string) error {
	if !domain.CanTransition(t.State, to) {
		return domain.ErrStateConflict
	}
	leased := to == domain.StateRunning || to == domain.StateValidating || to == domain.StateApplying
	// lease_id survives cancellation so that the holder's heartbeat learns about it.
	if _, err := tx.Exec(ctx, `UPDATE tasks SET state=$2, updated_at=clock_timestamp(),
		finished_at=CASE WHEN $3 THEN clock_timestamp() END,
		lease_until=CASE WHEN $4 THEN lease_until END WHERE id=$1`, t.ID, to, to.Terminal(), leased); err != nil {
		return err
	}
	if err := event(ctx, tx, t.ID, t.State, to, note); err != nil {
		return err
	}
	t.State = to
	return nil
}

// note records something worth seeing that does not change the state
// (from == to in task_events).
func note(ctx context.Context, tx pgx.Tx, t *taskRow, text string) error {
	if _, err := tx.Exec(ctx, `UPDATE tasks SET updated_at=clock_timestamp() WHERE id=$1`, t.ID); err != nil {
		return err
	}
	return event(ctx, tx, t.ID, t.State, t.State, text)
}

func event(ctx context.Context, tx pgx.Tx, taskID string, from, to domain.TaskState, note string) error {
	_, err := tx.Exec(ctx, `INSERT INTO task_events(task_id,from_state,to_state,note,at)
		VALUES($1,$2,$3,$4,clock_timestamp())`, taskID, from, to, note)
	return err
}

func setError(ctx context.Context, tx pgx.Tx, taskID, code, message string) error {
	_, err := tx.Exec(ctx, `UPDATE tasks SET error_code=$2, error_message=$3 WHERE id=$1`,
		taskID, clean(code, 100), clean(message, 2000))
	return err
}

// closeProposals ends every proposal that could still be approved or deployed.
func closeProposals(ctx context.Context, tx pgx.Tx, taskID, status string) error {
	if _, err := tx.Exec(ctx, `UPDATE approvals SET invalidated_at=clock_timestamp()
		WHERE consumed_at IS NULL AND invalidated_at IS NULL
		AND proposal_id IN (SELECT id FROM proposals WHERE task_id=$1)`, taskID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE proposals SET status=$2 WHERE task_id=$1 AND status IN ('open','approved')`, taskID, status)
	return err
}

func expireTask(ctx context.Context, tx pgx.Tx, t *taskRow, why string) error {
	if err := closeProposals(ctx, tx, t.ID, "expired"); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateExpired, why)
}

// releaseLease handles a propose lease that nobody will finish.
func releaseLease(ctx context.Context, tx pgx.Tx, t *taskRow, why string) error {
	if _, err := tx.Exec(ctx, `UPDATE tasks SET lease_id=NULL, lease_until=NULL WHERE id=$1`, t.ID); err != nil {
		return err
	}
	if t.Attempts < domain.TaskTypeOf(t.Type).MaxAttempts {
		return transition(ctx, tx, t, domain.StateQueued, why)
	}
	if err := setError(ctx, tx, t.ID, "attempts_exhausted", i18n.T("Úkol se nepodařilo dokončit ani po opakovaných pokusech.")); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateFailed, i18n.T("vyčerpány pokusy"))
}

// clean makes externally supplied text storable (PostgreSQL rejects NUL and
// invalid UTF-8) and bounds its length in bytes.
func clean(s string, max int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "?"), "\x00", "")
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max]
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v) // only our own marshalable types
	return b
}
