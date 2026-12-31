package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOutboundServicesAnswerHealthcheck(t *testing.T) {
	rules := filepath.Join(t.TempDir(), "egress.json")
	for name, tc := range map[string]struct {
		args []string
		env  map[string]string
	}{
		"gateway": {env: map[string]string{"HUB_GATEWAY_KEY": "k"}},
		"egress":  {env: map[string]string{"HUB_EGRESS_RULES_FILE": rules}},
		// The test binary does not speak MCP, so the program here is one that
		// answers nothing and stays: the bridge must report unhealthy.
		"mcp-bridge": {args: []string{"--", "/bin/cat"}, env: map[string]string{"HUB_BRIDGE_KEY": "k"}},
	} {
		t.Run(name, func(t *testing.T) {
			addr := freeAddr(t)
			t.Setenv("HUB_LISTEN", addr)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- commands[name].run(ctx, tc.args) }()
			var err error
			for range 100 {
				if err = runHealthcheck(context.Background(), nil); err == nil {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			healthy := name != "mcp-bridge"
			if (err == nil) != healthy {
				t.Errorf("healthcheck: %v", err)
			}
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("did not stop")
			}
		})
	}
}

func TestOutboundServicesRequireSettings(t *testing.T) {
	for _, name := range []string{"gateway", "egress", "mcp-bridge"} {
		for _, v := range []string{"HUB_GATEWAY_KEY", "HUB_EGRESS_RULES_FILE", "HUB_BRIDGE_KEY"} {
			t.Setenv(v, "")
			os.Unsetenv(v)
		}
		if err := commands[name].run(context.Background(), []string{"--", "/bin/cat"}); err == nil {
			t.Errorf("%s started without settings", name)
		}
	}
}
