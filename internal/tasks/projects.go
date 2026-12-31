package tasks

import (
	"context"
	"errors"
	"strings"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

// ProjectGrant allows one person to order work on one development project and
// to read its results. Only the host administrator manages grants.
type ProjectGrant struct {
	Principal string     `json:"principal"`
	Project   string     `json:"project"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

// errProject is deliberately the same for unknown and not granted projects.
var errProject = domain.ErrInvalid.WithMessage(i18n.T("Takový projekt nemáte k dispozici."))

// GrantProject is idempotent. The project need not be offered by a node yet.
func (s *Service) GrantProject(ctx context.Context, principal, project string) error {
	if strings.TrimSpace(project) != project || !validText(project, 100) {
		return domain.ErrInvalid.WithMessage(i18n.T("Neplatný název projektu."))
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		var principalID string
		var profile domain.Profile
		err := tx.QueryRow(ctx, `SELECT id, profile FROM principals WHERE name=$1`, principal).Scan(&principalID, &profile)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound.WithMessage(i18n.T("Účet neexistuje."))
		}
		if err != nil {
			return err
		}
		if profile != domain.ProfileAdult {
			return domain.ErrInvalid.WithMessage(i18n.T("Projekt lze přidělit jen dospělému."))
		}
		var grantID string
		err = tx.QueryRow(ctx, `INSERT INTO project_grants(principal_id,project) VALUES($1,$2)
			ON CONFLICT (principal_id,project) WHERE revoked_at IS NULL DO NOTHING RETURNING id`,
			principalID, project).Scan(&grantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "project.grant", "project_grant", grantID, "ok")
	})
}

// RevokeProject takes effect for the next claim and the next read.
func (s *Service) RevokeProject(ctx context.Context, principal, project string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var grantID string
		err := tx.QueryRow(ctx, `UPDATE project_grants g SET revoked_at=clock_timestamp() FROM principals p
			WHERE p.id=g.principal_id AND p.name=$1 AND g.project=$2 AND g.revoked_at IS NULL RETURNING g.id`,
			principal, project).Scan(&grantID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound.WithMessage(i18n.T("Takové přidělení neexistuje."))
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "project.revoke", "project_grant", grantID, "ok")
	})
}

// ListProjectGrants returns the history; an empty principal means everyone.
func (s *Service) ListProjectGrants(ctx context.Context, principal string) ([]ProjectGrant, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.name, g.project, g.created_at, g.revoked_at FROM project_grants g
		JOIN principals p ON p.id=g.principal_id WHERE $1='' OR p.name=$1 ORDER BY p.name, g.project, g.created_at`, principal)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (g ProjectGrant, err error) {
		err = r.Scan(&g.Principal, &g.Project, &g.CreatedAt, &g.RevokedAt)
		return
	})
	if out == nil {
		out = []ProjectGrant{}
	}
	return out, err
}
