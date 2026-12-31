package web

import (
	"context"
	"net/http"
	"testing"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
)

type startingMCP struct {
	foreignMCP
	state, order string
}

func (s startingMCP) Apps(context.Context, *domain.Identity) ([]connect.App, error) {
	return []connect.App{{ServerID: "s2", Wanted: "running", Revision: 1, Status: apps.Status{State: s.state, Revision: 1}}}, nil
}

func (s startingMCP) Confirmation(context.Context, *domain.Identity, string) (*connect.Confirmation, error) {
	return &connect.Confirmation{ID: "c1", State: s.order, Arguments: "{}"}, nil
}

// Waiting pages reload only once the Hub answers, like the other ones.
func TestWaitingPagesReload(t *testing.T) {
	for _, waits := range []bool{true, false} {
		f := newFake()
		cfg := f.config()
		s := startingMCP{state: "running", order: "done"}
		if waits {
			s = startingMCP{state: "stopped", order: "executing"}
		}
		cfg.MCP = s
		cfg.Parts = func(context.Context) domain.Parts { return domain.Parts{MCP: true} }
		a := serveApp(t, f, cfg)
		for _, path := range []string{"/settings/mcp", "/settings/mcp/s2", "/connections/mcp/confirmations/c1"} {
			body := a.status(a.get("adam", path), http.StatusOK)
			if waits {
				has(t, body, `src="/static/refresh.js"`, `id="obnova"`)
			} else {
				lacks(t, body, "refresh.js", `id="obnova"`)
			}
		}
		// The answer to a form is not reloaded: its address is not a page.
		body := a.status(a.post("adam", "/settings/mcp/s2/tools/t1/approve", "class", "read"), http.StatusBadRequest)
		lacks(t, body, "refresh.js")
	}
}
