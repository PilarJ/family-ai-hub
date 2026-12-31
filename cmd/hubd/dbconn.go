package main

import (
	"context"

	"familyhub/internal/config"
	"familyhub/internal/db"

	"github.com/jackc/pgx/v5/pgxpool"
)

// openPool connects as the restricted application role and refuses a schema
// this binary cannot run on.
func openPool(ctx context.Context) (*pgxpool.Pool, error) {
	var l config.Loader
	url := db.WithPassword(l.Required("HUB_DATABASE_URL"), l.String("HUB_APP_DB_PASSWORD", ""))
	maxConns := l.Int("HUB_DB_MAX_CONNS", 4)
	if err := l.Err(); err != nil {
		return nil, err
	}
	pool, err := db.Open(ctx, url, max(maxConns, 1))
	if err != nil {
		return nil, err
	}
	if err := db.CheckSchema(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
