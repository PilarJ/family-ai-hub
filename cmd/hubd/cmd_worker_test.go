package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"familyhub/internal/config"
	"familyhub/internal/domain"
)

func TestLoadOptions(t *testing.T) {
	write := func(raw string) string {
		p := filepath.Join(t.TempDir(), "options.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	for _, env := range appOptions {
		t.Setenv(env, "")
	}
	if err := loadOptions(write(`{"api_url":"http://hub","claude_max_turns":7,"claude_max_budget_usd":0.5,"deny_keywords":["a","b"],"claude_model":""}`)); err != nil {
		t.Fatal(err)
	}
	for env, want := range map[string]string{"HUB_API_URL": "http://hub", "HUB_CLAUDE_MAX_TURNS": "7",
		"HUB_CLAUDE_MAX_BUDGET_USD": "0.5", "HUB_DENY_KEYWORDS": "a,b"} {
		if got := os.Getenv(env); got != want {
			t.Errorf("%s=%q", env, got)
		}
	}
	for _, bad := range []string{`{"ld_preload":"x"}`, `{"api_url":{}}`, `{"node_token":"tajny-token"`} {
		err := loadOptions(write(bad))
		if err == nil || strings.Contains(err.Error(), "tajny-token") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestDemoOnlyModes(t *testing.T) {
	t.Setenv("HUB_OPTIONS_FILE", "")
	t.Setenv("HUB_DEMO", "false")
	t.Setenv("HUB_API_URL", "http://127.0.0.1:1")
	t.Setenv("HUB_NODE_TOKEN", "x")
	t.Setenv("HUB_TARGET_DIR", t.TempDir())
	t.Setenv("HUB_BACKUP_DIR", t.TempDir())
	t.Setenv("HUB_WORKER_MODE", "simulator")
	t.Setenv("HUB_VERIFIER", "demo")
	for _, run := range []func(context.Context, []string) error{runWorker, runApplier} {
		if err := run(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "demo") {
			t.Error(err)
		}
	}
}

func TestClaudeAccount(t *testing.T) {
	cred, err := claudeAccount("65532:65532", 0)
	if err != nil || cred.Uid != 65532 || cred.Gid != 65532 || len(cred.Groups) != 0 || cred.NoSetGroups {
		t.Fatal(cred, err)
	}
	if cred, err := claudeAccount("", 1000); cred != nil || err != nil {
		t.Fatal(cred, err)
	}
	for _, c := range []struct {
		spec string
		euid int
	}{{"", 0}, {"0:65532", 0}, {"65532:0", 0}, {"65532", 0}, {"-1:5", 0}, {"a:b", 0}, {"65532:65532", 1000}} {
		if _, err := claudeAccount(c.spec, c.euid); err == nil {
			t.Error(c)
		}
	}
}

// Nothing is deployed automatically unless the owner lists entities; only the
// demo brings its own list.
func TestAutoApplyDefault(t *testing.T) {
	action := "- id: a\n  actions:\n    - action: switch.turn_on\n      target:\n        entity_id: switch.demo_bojler\n"
	files := []domain.FileChange{{Path: "automations.yaml", After: &action}}
	t.Setenv("HUB_AUTO_APPLY_ENTITIES", "")
	var l config.Loader
	if workerPolicy(&l, false).AutoCheck(files).OK {
		t.Error("empty list deploys")
	}
	if c := workerPolicy(&l, true).AutoCheck(files); !c.OK {
		t.Error(c.Detail)
	}
	t.Setenv("HUB_AUTO_APPLY_ENTITIES", "light.x")
	if workerPolicy(&l, true).AutoCheck(files).OK {
		t.Error("an explicit list replaces the demo one")
	}
}
