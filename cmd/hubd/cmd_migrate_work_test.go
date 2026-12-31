package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"familyhub/internal/db/dbtest"
)

// work-migrate registers the company worker from the token file; without the
// file there is nothing to do and nothing fails.
func TestEnsureWorkNodeFromFile(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	url := pool.Config().ConnString()
	path := filepath.Join(t.TempDir(), "work_node_token")
	count := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM nodes WHERE kind='work' AND revoked_at IS NULL`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := ensureWorkNode(ctx, url, path); err != nil || count() != 0 {
		t.Fatalf("without a file: %v, %d nodes", err, count())
	}
	if err := os.WriteFile(path, []byte("hubn_0123456789abcdef0123456789abcdef\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := ensureWorkNode(ctx, url, path); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(); n != 1 {
		t.Fatalf("%d work nodes", n)
	}
}

// A restore migrates "hub_restore" first and then carries revocations over from
// the live database. A node registered there would be revoked by that step and,
// with the same token, stay revoked.
func TestWorkNodeIsRegisteredOnlyInTheLiveDatabase(t *testing.T) {
	for url, want := range map[string]bool{
		"postgres://hub:p@work-postgres:5432/hub?sslmode=disable":         true,
		"postgres://hub@work-postgres:5432/hub_restore?sslmode=disable":   false,
		"postgres://hub@work-postgres:5432/hub_prev":                      false,
		"postgres://hub@work-postgres:5432/?sslmode=disable&dbname=other": false,
	} {
		if got := liveDatabase(url); got != want {
			t.Errorf("%s: %v, want %v", url, got, want)
		}
	}
}
