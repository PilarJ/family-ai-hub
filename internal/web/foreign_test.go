package web

// Text of a foreign server or client must show all it contains on every page
// that carries it.

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"strings"
	"testing"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
)

// Variation selector, filler, line separator, direction override, tag
// character, two no-break spaces and the blank braille pattern.
const (
	unseen  = "\ufe01\u3164\u2028\u202e\U000E0041\u00a0\u202f\u2800"
	spelled = "[U+FE01][U+3164][U+2028][U+202E][U+E0041]  [U+2800]"
	exactly = "[U+FE01][U+3164][U+2028][U+202E][U+E0041][U+00A0][U+202F][U+2800]"
)

// foreignMCP answers the reading pages with hidden characters in every text
// that somebody outside the Hub wrote.
type foreignMCP struct{ MCP }

func dirty(field string) string { return field + unseen }

func dirtyJSON(field string) json.RawMessage {
	return json.RawMessage(`{"` + dirty(field+"Key") + `":"` + dirty(field+"Value") + `"}`)
}

func (foreignMCP) Servers(context.Context, *domain.Identity) ([]connect.Server, error) {
	return []connect.Server{{ID: "s1", Name: dirty("serverName"), URL: dirty("serverURL"), Kind: "remote", Auth: "oauth", Enabled: true, ClientManual: true, ClientIssuer: dirty("issuer")},
		{ID: "s2", Name: "app", Kind: "app", Auth: "none"}}, nil
}

func (foreignMCP) Unrevoked(context.Context, *domain.Identity) ([]connect.Unrevoked, error) {
	return []connect.Unrevoked{{Server: dirty("unrevoked"), Member: "Eva"}}, nil
}

func (foreignMCP) Undecided(context.Context, *domain.Identity) (int, error) { return 0, nil }

func (foreignMCP) Apps(context.Context, *domain.Identity) ([]connect.App, error) {
	a := connect.App{ServerID: "s2", Wanted: "running", Revision: 1,
		Status: apps.Status{State: "failed", Revision: 1, Error: dirty("appError"), Pinned: dirty("pinned")}}
	a.Definition.Reference = dirty("reference")
	a.Definition.LAN = []string{dirty("lan")}
	return []connect.App{a}, nil
}

func (foreignMCP) Tools(context.Context, *domain.Identity, string) ([]connect.Tool, error) {
	return []connect.Tool{{ID: "t1", Name: dirty("toolName"), Description: dirty("description"), InputSchema: dirtyJSON("schema"),
		Present: true, State: "pending", DestructiveHint: true, Changed: true,
		ApprovedDescription: dirty("oldDescription"), ApprovedSchema: dirtyJSON("oldSchema"), Warning: "w"}}, nil
}

func (foreignMCP) MyAccounts(context.Context, *domain.Identity) ([]connect.Account, error) {
	return []connect.Account{{ServerID: "s1", Server: dirty("accountServer"), Auth: "oauth", CanManage: true}}, nil
}

func (foreignMCP) ConnectionServers(context.Context, *domain.Identity, string) ([]connect.ConnectionServer, error) {
	return []connect.ConnectionServer{{ServerID: "s1", Server: dirty("offeredServer")}}, nil
}

func foreignOrder() connect.Confirmation {
	return connect.Confirmation{ID: "c1", Tool: dirty("orderTool"), Server: dirty("orderServer"), Member: dirty("member"),
		Arguments: string(dirtyJSON("arguments")), Hash: "h", State: "done", Result: dirty("result") + "\nsecond"}
}

func (foreignMCP) Confirmations(context.Context, *domain.Identity) ([]connect.Confirmation, error) {
	return []connect.Confirmation{foreignOrder()}, nil
}

func (foreignMCP) Confirmation(context.Context, *domain.Identity, string) (*connect.Confirmation, error) {
	c := foreignOrder()
	return &c, nil
}

// foreignClients names every AI client as its registration could.
type foreignClients struct{ fakeAccounts }

func (a foreignClients) ListConnections(ctx context.Context, id *domain.Identity, name string) ([]domain.Connection, error) {
	list, err := a.fakeAccounts.ListConnections(ctx, id, name)
	for i := range list {
		list[i].ClientName = dirty("client")
	}
	return list, err
}

func TestForeignTextShowsAllItContains(t *testing.T) {
	f := newFake()
	cfg := f.config()
	cfg.MCP = foreignMCP{}
	cfg.Accounts = foreignClients{fakeAccounts{f}}
	cfg.Parts = func(context.Context) domain.Parts { return domain.Parts{MCP: true} }
	a := serveApp(t, f, cfg)

	check := func(name, body string, fields ...string) {
		t.Helper()
		body = html.UnescapeString(body)
		for _, r := range unseen {
			// Templates may set their own no-break spaces.
			if r != '\u00a0' && strings.ContainsRune(body, r) {
				t.Errorf("%s carries %U as it is", name, r)
			}
		}
		for _, field := range fields {
			// Where something is decided every character is spelled out.
			want := field + exactly
			if name == "/settings/mcp" || name == "/connections/mcp/confirmations" {
				want = field + spelled
			}
			if !strings.Contains(body, want) {
				t.Errorf("%s does not spell out the %s", name, field)
			}
		}
	}
	page := func(path string, fields ...string) {
		t.Helper()
		check(path, a.status(a.get("adam", path), http.StatusOK), fields...)
	}
	page("/settings/mcp", "serverName", "serverURL")
	page("/settings/mcp/s1", "serverName", "serverURL", "toolName", "description", "schemaKey", "schemaValue",
		"oldDescription", "oldSchemaKey", "oldSchemaValue", "issuer")
	page("/settings/mcp/s2", "reference", "pinned", "lan", "appError")
	page("/connections/mcp", "accountServer", "offeredServer", "client")
	page("/connections/mcp/confirmations", "orderServer", "orderTool", "member")
	page("/connections/mcp/confirmations/c1", "orderServer", "orderTool", "member", "argumentsKey", "argumentsValue", "result")
	page("/connections", "client")
	page("/connections/oauth-adam/revoke", "client")
	// What went wrong with a form names the tool too.
	check("warning", a.status(a.post("adam", "/settings/mcp/s1/tools/t1/approve", "class", "read"), http.StatusBadRequest), "toolName")
}
