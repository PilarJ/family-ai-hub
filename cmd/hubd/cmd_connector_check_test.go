package main

import (
	"context"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
)

func TestConnectorCheckValidation(t *testing.T) {
	good := connectorCheck{Client: "claude-iphone", Capability: "read", Status: "not_run"}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]connectorCheck{
		"status":     {Client: "a", Capability: "b", Status: "ok"},
		"client":     {Capability: "b", Status: "failed"},
		"capability": {Client: "a", Status: "failed"},
		"long note":  {Client: "a", Capability: "b", Status: "failed", Note: strings.Repeat("x", maxConnectorNote+1)},
	} {
		if bad.validate() == nil {
			t.Error(name, "accepted")
		}
	}
}

func TestConnectorCheckRecordAndList(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	want := connectorCheck{Client: "chatgpt-dot-iphone", Capability: "task_create", Mode: "chat", Status: "failed", Note: "bez pluginu"}
	if err := recordConnectorCheck(ctx, pool, want); err != nil {
		t.Fatal(err)
	}
	list, err := listConnectorChecks(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Status != "failed" || list[0].Note != "bez pluginu" || list[0].CheckedAt.IsZero() {
		t.Fatalf("%+v", list)
	}
}
