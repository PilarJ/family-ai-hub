package web

import (
	"context"
	"net/http"
	"testing"

	"familyhub/internal/connect"
	"familyhub/internal/domain"
)

type waitingMCP struct{ foreignMCP }

func (waitingMCP) Confirmation(context.Context, *domain.Identity, string) (*connect.Confirmation, error) {
	return &connect.Confirmation{ID: "c1", State: "waiting", Arguments: "{}", CanDecide: true}, nil
}

func TestConfirmationSaysWhoCanReachIt(t *testing.T) {
	const onlyHere, home = "jen na počítači, kde Hub běží", "jen v domácí síti"
	for address, local := range map[string]bool{
		"http://127.0.0.1:8470": true, "http://localhost:8470": true, "http://[::1]:8470": true,
		"https://hub.lan:8470": false, "https://192.168.1.10:8470": false,
	} {
		f := newFake()
		cfg := f.config()
		cfg.MCP, cfg.BaseURL = waitingMCP{}, address
		cfg.Parts = func(context.Context) domain.Parts { return domain.Parts{MCP: true} }
		a := serveApp(t, f, cfg)
		for _, path := range []string{"/connections/mcp/confirmations", "/connections/mcp/confirmations/c1"} {
			body := a.status(a.get("adam", path), http.StatusOK)
			if local {
				has(t, body, onlyHere, "Zpřístupnění v domácí síti", "./hub install --prod")
				lacks(t, body, home)
			} else {
				has(t, body, home)
				lacks(t, body, onlyHere)
			}
		}
	}
}
