package main

import (
	"context"
	"testing"

	"familyhub/internal/db/dbtest"
)

func TestAdminProjectCommands(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	if _, err := pool.Exec(ctx, `INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','adam','Adam')`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HUB_DATABASE_URL", pool.Config().ConnString())
	t.Setenv("HUB_APP_DB_PASSWORD", "")
	for _, args := range [][]string{
		{"project", "grant", "--principal", "adam", "--project", "demo"},
		{"project", "list", "--json"},
		{"project", "revoke", "--principal", "adam", "--project", "demo"},
		{"project", "list"},
	} {
		if err := runAdmin(ctx, args); err != nil {
			t.Fatal(args, err)
		}
	}
	if runAdmin(ctx, []string{"project", "grant", "--principal", "adam"}) == nil {
		t.Fatal("missing --project accepted")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit WHERE operation IN ('project.grant','project.revoke')`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
