package httpapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/mcpapi"
	"familyhub/internal/oauth"
	"familyhub/internal/tasks"
	"familyhub/internal/web"
	"familyhub/internal/work"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type pat string

func (p pat) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(p))
	return http.DefaultTransport.RoundTrip(r)
}

type noInvoices struct{}

func (noInvoices) Summary(context.Context, time.Time) (work.Summary, error) {
	return work.Summary{}, domain.ErrUnavailable
}

func fetch(t *testing.T, req *http.Request) (*http.Response, string) {
	t.Helper()
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res, string(raw)
}

// mcpCreate returns the structured and the text answer of task_create.
func mcpCreate(t *testing.T, url, token string, args map[string]any) (map[string]any, string) {
	t.Helper()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: pat(token)}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "task_create", Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("task_create: %+v %v", res, err)
	}
	return res.StructuredContent.(map[string]any), res.Content[0].(*mcp.TextContent).Text
}

func restCreate(t *testing.T, url, token, body string) (path, id string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url+"/v1/tasks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	res, raw := fetch(t, req)
	var out struct {
		ID         string `json:"id"`
		DetailPath string `json:"detail_path"`
	}
	if res.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &out) != nil || out.ID == "" {
		t.Fatalf("POST /v1/tasks: %d %s", res.StatusCode, raw)
	}
	return out.DetailPath, out.ID
}

type listener struct {
	url string
	srv *httptest.Server
}

func listen() listener {
	srv := httptest.NewUnstartedServer(nil)
	return listener{"http://" + srv.Listener.Addr().String(), srv}
}

func (l listener) start(t *testing.T, h http.Handler) {
	l.srv.Config.Handler = h
	l.srv.Start()
	t.Cleanup(l.srv.Close)
}

// Every listener must name a detail address that it, or the web UI behind it,
// really serves.
func TestDetailPathLeadsToTheTask(t *testing.T) {
	ctx := context.Background()

	t.Run("private", func(t *testing.T) {
		pool := dbtest.New(t)
		accounts := identity.New(pool)
		queue := tasks.New(tasks.Config{Pool: pool})
		if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult}); err != nil {
			t.Fatal(err)
		}
		token, _, err := accounts.CreatePAT(ctx, nil, "adam", "test")
		if err != nil {
			t.Fatal(err)
		}
		invite, _, err := accounts.CreateInvite(ctx, nil, "adam", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		session, _, err := accounts.AcceptInvite(ctx, invite, "vymyslene-heslo-42", domain.AudiencePrivate)
		if err != nil {
			t.Fatal(err)
		}
		l := listen()
		as, err := oauth.New(oauth.Config{Pool: pool, Identity: accounts, Audience: domain.AudiencePrivate, BaseURL: l.url})
		if err != nil {
			t.Fatal(err)
		}
		ui := web.New(web.Config{Accounts: accounts, Sessions: accounts, Tasks: queue, Nodes: queue, Pool: pool,
			SessionToken: as.SessionToken, SetSession: as.SetSession, ClearSession: as.ClearSession})
		l.start(t, httpapi.NewPrivate(httpapi.Deps{Auth: accounts, Tasks: queue, Work: queue, UIRoutes: ui.Routes,
			BaseURL: l.url, Audience: domain.AudiencePrivate, MCP: mcpapi.New(mcpapi.Config{Version: "test", Tasks: queue})}))
		cookie := httptest.NewRecorder()
		as.SetSession(cookie, session, false)

		follow := func(path, id string) {
			t.Helper()
			if path != "/tasks/"+id {
				t.Errorf("detail_path %q, want the web page of %s", path, id)
			}
			req, _ := http.NewRequest("GET", l.url+path, nil)
			req.AddCookie(cookie.Result().Cookies()[0])
			if res, page := fetch(t, req); res.StatusCode != 200 || !strings.Contains(page, "<code>"+id+"</code>") {
				t.Errorf("GET %s: %d, the page does not show task %s", path, res.StatusCode, id)
			}
		}
		path, id := restCreate(t, l.url, token,
			`{"type":"text.summarize","space":"private","instruction":"Shrň týden","idempotency_key":"rest"}`)
		follow(path, id)
		out, _ := mcpCreate(t, l.url, token, map[string]any{"type": "text.summarize", "space": "private",
			"instruction": "Shrň týden", "idempotency_key": "mcp"})
		path, _ = out["detail_path"].(string)
		follow(path, out["id"].(string))

		// The tunnel serves neither the web UI nor REST, so it names no address.
		p := listen()
		p.start(t, httpapi.NewPublic(httpapi.Deps{Auth: accounts, Tasks: queue, UIRoutes: ui.Routes,
			BaseURL: p.url, Audience: domain.AudiencePrivate, MCP: mcpapi.New(mcpapi.Config{Version: "test", Tasks: queue})}))
		out, text := mcpCreate(t, p.url, token, map[string]any{"type": "text.summarize", "space": "private",
			"instruction": "Shrň týden", "idempotency_key": "public"})
		if path, ok := out["detail_path"]; ok || strings.Contains(text, "/tasks/") || !strings.Contains(text, "task_get") {
			t.Errorf("public task_create: detail_path %v, text %q", path, text)
		}
		for _, dead := range []string{"/tasks/", "/v1/tasks/"} {
			req, _ := http.NewRequest("GET", p.url+dead+out["id"].(string), nil)
			req.Header.Set("Authorization", "Bearer "+token)
			if res, _ := fetch(t, req); res.StatusCode != 404 {
				t.Errorf("public GET %s: %d; if the route exists now, return it as detail_path", dead, res.StatusCode)
			}
		}
	})

	t.Run("work", func(t *testing.T) {
		pool := dbtest.New(t)
		accounts := identity.New(pool)
		queue := tasks.New(tasks.Config{Pool: pool, WorkRealm: true})
		if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "ucetni", DisplayName: "Účetní", Profile: domain.ProfileAdult}); err != nil {
			t.Fatal(err)
		}
		if err := accounts.Grant(ctx, nil, "ucetni", "work", domain.RoleWorkReader); err != nil {
			t.Fatal(err)
		}
		token, _, err := accounts.CreatePAT(ctx, nil, "ucetni", "test")
		if err != nil {
			t.Fatal(err)
		}
		l := listen()
		l.start(t, httpapi.NewWork(httpapi.Deps{Auth: accounts, Tasks: queue, Work: queue, WorkInvoices: noInvoices{},
			BaseURL: l.url, Audience: domain.AudiencePrivate,
			MCP: mcpapi.New(mcpapi.Config{Version: "test", Tasks: queue, WorkInvoices: noInvoices{}})}))

		follow := func(path, id string) {
			t.Helper()
			req, _ := http.NewRequest("GET", l.url+path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			res, raw := fetch(t, req)
			var got domain.Task
			if res.StatusCode != 200 || json.Unmarshal([]byte(raw), &got) != nil || got.ID != id {
				t.Errorf("GET %q: %d %.200s, want task %s", path, res.StatusCode, raw, id)
			}
		}
		path, id := restCreate(t, l.url, token,
			`{"type":"work.invoice_summary","space":"work","instruction":"2026-12-31","idempotency_key":"rest"}`)
		follow(path, id)
		out, _ := mcpCreate(t, l.url, token, map[string]any{"type": "work.invoice_summary", "space": "work",
			"instruction": "2026-12-31", "idempotency_key": "mcp"})
		path, _ = out["detail_path"].(string)
		follow(path, out["id"].(string))
	})
}

type realSource struct{}

func (realSource) Summary(_ context.Context, asOf time.Time) (work.Summary, error) {
	return work.Summary{AsOf: asOf.Format("2006-01-02"), Source: "účetnictví", Currencies: []work.CurrencyTotal{}}, nil
}

// A demo installation marks the immediate overview even when the source does
// not, in the structured answer as well as in the text.
func TestImmediateOverviewKeepsDemoMark(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	accounts := identity.New(pool)
	if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "ucetni", DisplayName: "Účetní", Profile: domain.ProfileAdult}); err != nil {
		t.Fatal(err)
	}
	if err := accounts.Grant(ctx, nil, "ucetni", "work", domain.RoleWorkReader); err != nil {
		t.Fatal(err)
	}
	token, _, err := accounts.CreatePAT(ctx, nil, "ucetni", "test")
	if err != nil {
		t.Fatal(err)
	}
	l := listen()
	l.start(t, httpapi.NewWork(httpapi.Deps{Auth: accounts, WorkInvoices: realSource{}, Demo: true,
		BaseURL: l.url, Audience: domain.AudiencePrivate,
		MCP: mcpapi.New(mcpapi.Config{Version: "test", WorkInvoices: realSource{}, Demo: true})}))
	req, _ := http.NewRequest("GET", l.url+"/v1/work-invoices/summary", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	if res, raw := fetch(t, req); res.StatusCode != 200 || !strings.Contains(raw, `"demo":true`) {
		t.Errorf("REST: %d %s", res.StatusCode, raw)
	}
	s, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: l.url + "/mcp", HTTPClient: &http.Client{Transport: pat(token)}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "work_invoice_summary"})
	if err != nil || res.IsError {
		t.Fatalf("MCP: %+v %v", res, err)
	}
	if raw, _ := json.Marshal(res.StructuredContent); !strings.Contains(string(raw), `"demo":true`) ||
		!strings.Contains(res.Content[0].(*mcp.TextContent).Text, "DEMO") {
		t.Errorf("MCP: %s", raw)
	}
}
