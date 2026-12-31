package todo

import (
	"context"

	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// Terms are the open tasks the caller sees that have a term, every prepared
// occurrence of a series among them, earliest first and at most limit.
func Terms(ctx context.Context, c *ops.Call, limit int) ([]Todo, error) {
	return query(ctx, c, `t.status='open' AND `+day+` IS NOT NULL`, `ORDER BY `+day+`, t.due_at NULLS FIRST, o.id LIMIT @limit`,
		pgx.NamedArgs{"home": c.Location.String(), "limit": limit, "now": c.Now})
}
