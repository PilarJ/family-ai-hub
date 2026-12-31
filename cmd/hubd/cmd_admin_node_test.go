package main

import (
	"context"
	"testing"

	"familyhub/internal/db/dbtest"
)

func TestNodeCreateRequiresEngine(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	t.Setenv("HUB_DATABASE_URL", pool.Config().ConnString())
	t.Setenv("HUB_APP_DB_PASSWORD", "")
	if runAdmin(ctx, []string{"node", "create", "--name", "a", "--kind", "simulator", "--queues", "home"}) == nil {
		t.Fatal("node created without --engine")
	}
	if runAdmin(ctx, []string{"node", "create", "--name", "a", "--kind", "ha_bridge", "--engine", "local", "--queues", "home"}) == nil {
		t.Fatal("local ha_bridge accepted")
	}
	if err := runAdmin(ctx, []string{"node", "create", "--name", "a", "--kind", "ha_bridge", "--engine", "cloud", "--queues", "home", "--json"}); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"node", "list"}, {"node", "list", "--json"}} {
		if err := runAdmin(ctx, args); err != nil {
			t.Fatal(err)
		}
	}
}
