// Package memory implements domain.Memories: notes, sharing, attachments and
// export. All authorization of memory content lives here.
package memory

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"regexp"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Service struct{ pool *pgxpool.Pool }

var _ domain.Memories = (*Service)(nil)

func New(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

const columns = `m.id, m.space_id, s.slug, m.author_id, p.display_name, m.text, m.source, m.status,
	m.version, m.valid_until, m.voice_allowed, m.created_at, m.updated_at`

const joins = ` JOIN spaces s ON s.id = m.space_id JOIN principals p ON p.id = m.author_id `

var uuidRE = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func scanMemory(row pgx.Row, extra ...any) (m domain.Memory, err error) {
	err = row.Scan(append([]any{&m.ID, &m.SpaceID, &m.Space, &m.AuthorID, &m.AuthorName, &m.Text, &m.Source, &m.Status,
		&m.Version, &m.ValidUntil, &m.VoiceAllowed, &m.CreatedAt, &m.UpdatedAt}, extra...)...)
	m.CreatedAt, m.UpdatedAt = m.CreatedAt.UTC(), m.UpdatedAt.UTC()
	if m.ValidUntil != nil {
		t := m.ValidUntil.UTC()
		m.ValidUntil = &t
	}
	return m, err
}

// load returns a record the caller may see, or ErrNotFound. lock is appended as
// a row locking clause.
func load(ctx context.Context, db querier, sc scope, memoryID, lock string) (domain.Memory, error) {
	if !uuidRE.MatchString(memoryID) {
		return domain.Memory{}, domain.ErrNotFound
	}
	where, args := sc.visible(true)
	args = append(args, memoryID)
	sql := `SELECT ` + columns + ` FROM memories m` + joins + `WHERE ` + where + ` AND m.id = $6::uuid ` + lock
	m, err := scanMemory(db.QueryRow(ctx, sql, args...))
	if errors.Is(err, pgx.ErrNoRows) {
		return m, domain.ErrNotFound
	}
	return m, err
}

// finish is deferred by every public method: refusals are audited and nothing
// but *domain.Error leaves the package.
func (s *Service) finish(ctx context.Context, id *domain.Identity, op, objType, objID string, errp *error) {
	err := *errp
	if err == nil {
		return
	}
	var de *domain.Error
	if !errors.As(err, &de) {
		// Database messages may quote row data, so only the code is logged.
		var pe *pgconn.PgError
		code := ""
		if errors.As(err, &pe) {
			code = pe.Code
		}
		slog.ErrorContext(ctx, "memory operation failed", "operation", op, "sqlstate", code,
			"canceled", errors.Is(err, context.Canceled), "correlation_id", domain.CorrelationFrom(ctx))
		*errp = domain.ErrInternal
		return
	}
	if id != nil && (errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrForbidden)) {
		if !uuidRE.MatchString(objID) {
			objID = "" // caller supplied text must not reach the audit
		}
		audit.Denied(context.WithoutCancel(ctx), s.pool, id, op, objType, objID, err)
	}
}

func (s *Service) Get(ctx context.Context, id *domain.Identity, memoryID string) (m domain.Memory, err error) {
	defer s.finish(ctx, id, "memory.get", "memory", memoryID, &err)
	if id == nil {
		return m, domain.ErrUnauthorized
	}
	if m, err = load(ctx, s.pool, newScope(id), memoryID, ""); err != nil {
		return domain.Memory{}, err
	}
	m.Recipients, err = recipientsOf(ctx, s.pool, m)
	return m, err
}

func (s *Service) Export(ctx context.Context, id *domain.Identity, w io.Writer) (err error) {
	defer s.finish(ctx, id, "memory.export", "memory", "", &err)
	if id == nil {
		return domain.ErrUnauthorized
	}
	where, args := newScope(id).visible(true)
	rows, err := s.pool.Query(ctx, `SELECT `+columns+` FROM memories m`+joins+`WHERE `+where+` ORDER BY m.created_at, m.id`, args...)
	if err != nil {
		return err
	}
	// Collected first so that a slow download does not hold a pool connection.
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (domain.Memory, error) { return scanMemory(r) })
	if err != nil {
		return err
	}
	if err := audit.Write(ctx, s.pool, id, "memory.export", "memory", "", "ok"); err != nil {
		return err
	}
	enc := json.NewEncoder(w)
	for _, m := range all {
		if err := enc.Encode(m); err != nil {
			return domain.ErrUnavailable.WithMessage(i18n.T("Export se nepodařilo odeslat."))
		}
	}
	return nil
}

// recipientsOf lists everyone who can read an existing record.
func recipientsOf(ctx context.Context, db querier, m domain.Memory) ([]string, error) {
	return recipients(ctx, db, m.SpaceID, m.Status == statusProposed, m.AuthorID, m.VoiceAllowed)
}

func recipients(ctx context.Context, db querier, spaceID string, proposed bool, authorID string, voice bool) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT p.display_name FROM memberships mm JOIN principals p ON p.id = mm.principal_id
		WHERE mm.space_id = $1::uuid AND mm.revoked_at IS NULL AND p.status = 'active'
		  AND CASE WHEN $2::boolean THEN mm.role = 'parent' OR p.id = $3::uuid
		      ELSE (mm.role <> 'voice' AND p.profile <> 'voice') OR $4::boolean END
		ORDER BY p.display_name, p.id`, spaceID, proposed, authorID, voice)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
