// Package dbtest gives each test its own freshly migrated PostgreSQL database.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"familyhub/internal/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// New skips without HUB_TEST_DATABASE_URL unless HUB_TEST_REQUIRE_DB is set.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	base := os.Getenv("HUB_TEST_DATABASE_URL")
	if base == "" {
		if os.Getenv("HUB_TEST_REQUIRE_DB") != "" {
			t.Fatal("HUB_TEST_DATABASE_URL is required")
		}
		t.Skip("HUB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	conn, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, conn, 0, ""); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	pool, err := db.Open(ctx, u.String(), 10)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
