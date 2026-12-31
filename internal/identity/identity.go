// Package identity owns people, spaces, grants, invitations, tokens and
// browser sessions. Nothing here is cached: every request reads the current
// grants, so revocation is effective immediately.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	_ domain.Authenticator = (*Service)(nil)
	_ domain.Accounts      = (*Service)(nil)
	_ domain.Sessions      = (*Service)(nil)
)

type Service struct {
	pool *pgxpool.Pool

	// Failed logins for names without a local credential, so that they lock
	// out exactly like real accounts and lockout does not reveal who exists.
	mu      sync.Mutex
	unknown map[string]*failures
}

type failures struct {
	count int
	until time.Time
}

func New(pool *pgxpool.Pool) *Service {
	return &Service{pool: pool, unknown: map[string]*failures{}}
}

// HashToken is how high-entropy secrets are stored and looked up.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// NewToken returns prefix followed by 32 random bytes in base64url.
func NewToken(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails since Go 1.24
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

const authQuery = `
SELECT c.id::text, c.kind, c.last_used_at IS NULL OR c.last_used_at < now() - interval '1 minute',
       p.id::text, p.kind, p.profile, p.name, p.display_name, p.is_owner, p.status, p.allowed_tools,
       s.id::text, s.kind, s.slug, s.name, s.cloud_consent, m.role
FROM tokens t
JOIN connections c ON c.id = t.connection_id
JOIN principals p ON p.id = c.principal_id
LEFT JOIN memberships m ON m.principal_id = p.id AND m.revoked_at IS NULL
LEFT JOIN spaces s ON s.id = m.space_id
WHERE t.token_hash = $1 AND t.kind = 'access' AND (t.expires_at IS NULL OR t.expires_at > now())
  AND c.revoked_at IS NULL AND c.audience = $2 AND (c.kind <> 'pat' OR c.audience = 'private')
  AND p.status = 'active' AND p.revoked_at IS NULL
ORDER BY s.slug`

// Authenticate resolves a bearer or session token in one round trip.
func (s *Service) Authenticate(ctx context.Context, token string, aud domain.Audience) (*domain.Identity, error) {
	if token == "" || len(token) > 512 {
		return nil, domain.ErrUnauthorized
	}
	rows, err := s.pool.Query(ctx, authQuery, HashToken(token), string(aud))
	if err != nil {
		return nil, fmt.Errorf("authenticate: %w", err)
	}
	defer rows.Close()
	var id *domain.Identity
	var stale bool
	for rows.Next() {
		var got domain.Identity
		var spaceID, kind, slug, name, role *string
		var consent *bool
		p := &got.Principal
		if err := rows.Scan(&got.ConnectionID, &got.ConnectionKind, &stale,
			&p.ID, &p.Kind, &p.Profile, &p.Name, &p.DisplayName, &p.IsOwner, &p.Status, &p.AllowedTools,
			&spaceID, &kind, &slug, &name, &consent, &role); err != nil {
			return nil, fmt.Errorf("authenticate: %w", err)
		}
		if id == nil {
			id = &got
		}
		if spaceID != nil {
			id.Access = append(id.Access, domain.Access{
				Space: domain.Space{ID: *spaceID, Kind: domain.SpaceKind(*kind), Slug: *slug, Name: *name, CloudConsent: *consent},
				Role:  domain.Role(*role),
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("authenticate: %w", err)
	}
	if id == nil {
		return nil, domain.ErrUnauthorized
	}
	if stale {
		s.touch(ctx, id.ConnectionID)
	}
	return id, nil
}

// touch records the last use. SKIP LOCKED keeps it from ever waiting on a
// concurrent revocation or another request of the same connection.
func (s *Service) touch(ctx context.Context, connectionID string) {
	_, err := s.pool.Exec(ctx, `UPDATE connections SET last_used_at = now() WHERE id IN (
		SELECT id FROM connections WHERE id = $1
		AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')
		FOR UPDATE SKIP LOCKED)`, connectionID)
	if err != nil {
		slog.WarnContext(ctx, "last_used_at update failed", "err", err)
	}
}

// inTx runs fn in a transaction.
func (s *Service) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, fn)
}

// Load returns the current identity of an active account without a credential.
// It is for the Hub's own work on somebody's behalf, such as checking right
// before a reminder is sent that its recipient may still read it.
func Load(ctx context.Context, tx pgx.Tx, principalID string) (*domain.Identity, error) {
	rows, err := tx.Query(ctx, `SELECT p.id::text, p.kind, p.profile, p.name, p.display_name, p.is_owner, p.status, p.allowed_tools,
		s.id::text, s.kind, s.slug, s.name, s.cloud_consent, m.role
		FROM principals p
		LEFT JOIN memberships m ON m.principal_id = p.id AND m.revoked_at IS NULL
		LEFT JOIN spaces s ON s.id = m.space_id
		WHERE p.id = $1 AND p.status = 'active' AND p.revoked_at IS NULL ORDER BY s.slug`, principalID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var id *domain.Identity
	for rows.Next() {
		var p domain.Principal
		var spaceID, kind, slug, name, role *string
		var consent *bool
		if err := rows.Scan(&p.ID, &p.Kind, &p.Profile, &p.Name, &p.DisplayName, &p.IsOwner, &p.Status, &p.AllowedTools,
			&spaceID, &kind, &slug, &name, &consent, &role); err != nil {
			return nil, err
		}
		if id == nil {
			id = &domain.Identity{Principal: p}
		}
		if spaceID != nil {
			id.Access = append(id.Access, domain.Access{
				Space: domain.Space{ID: *spaceID, Kind: domain.SpaceKind(*kind), Slug: *slug, Name: *name, CloudConsent: *consent},
				Role:  domain.Role(*role)})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if id == nil {
		return nil, domain.ErrNotFound
	}
	return id, nil
}
