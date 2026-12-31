package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/mcpapi"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type hub struct {
	auth     *fakeAuth
	memories *fakeMemories
	tasks    *fakeTasks
	queue    *fakeQueue
	deps     Deps
}

func newHub() *hub {
	voice := person("mikrofon", domain.ProfileVoice, domain.ConnPAT, domain.Access{Space: spaceFamily, Role: domain.RoleVoice})
	child := person("baruska", domain.ProfileChild, domain.ConnPAT, domain.Access{Space: spaceFamily, Role: domain.RoleMember})
	narrow := adult("omezeny", domain.ConnPAT)
	narrow.Principal.AllowedTools = []string{domain.ToolWhoami, domain.ToolMemorySearch, domain.ToolWorkInvoices}
	accountant := adult("ucetni", domain.ConnPAT)
	accountant.Access = append(accountant.Access, domain.Access{Space: spaceWork, Role: domain.RoleWorkReader})

	h := &hub{
		auth: &fakeAuth{tokens: map[string]*domain.Identity{
			"adam": adult("adam", domain.ConnOAuth), "eva": adult("eva", domain.ConnPAT),
			"session": adult("adam", domain.ConnSession), "voice": voice, "child": child,
			"narrow": narrow, "accountant": accountant,
		}},
		memories: &fakeMemories{}, tasks: &fakeTasks{}, queue: &fakeQueue{},
	}
	h.deps = Deps{Auth: h.auth, Memories: h.memories, Tasks: h.tasks, Work: h.queue, Home: fakeHome{},
		BaseURL: "https://hub.example.test", Audience: domain.AudiencePrivate, MetricsToken: "metrics-secret", Version: "test"}
	h.deps.MCP = mcpapi.New(mcpapi.Config{Version: "test", Memories: h.memories, Tasks: h.tasks, Home: fakeHome{}})
	return h
}

type bearerTransport string

func (t bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(t))
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearerTransport(token)}, DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Errorf("connect %s: %v", token, err)
		return nil
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func call(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Errorf("%s: %v", tool, err)
		return &mcp.CallToolResult{IsError: true}, ""
	}
	raw, _ := json.Marshal(res)
	return res, string(raw)
}

func serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func TestMCPParallelIdentitiesStaySeparate(t *testing.T) {
	h := newHub()
	srv := serve(t, NewPrivate(h.deps))

	var wg sync.WaitGroup
	for _, name := range []string{"adam", "eva"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := connect(t, srv.URL, name)
			if s == nil {
				return
			}
			call(t, s, "memory_save", map[string]any{"text": "tajemství " + name})
			for range 20 {
				_, who := call(t, s, "whoami", nil)
				if !strings.Contains(who, `"id":"p-`+name+`"`) {
					t.Errorf("%s sees identity %s", name, who)
					return
				}
				_, found := call(t, s, "memory_search", map[string]any{"query": "tajemství"})
				for _, other := range []string{"adam", "eva"} {
					if strings.Contains(found, "tajemství "+other) != (other == name) {
						t.Errorf("%s search result wrong: %s", name, found)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestMCPRevocationInOpenSession(t *testing.T) {
	h := newHub()
	srv := serve(t, NewPrivate(h.deps))
	s := connect(t, srv.URL, "eva")
	if res, _ := call(t, s, "whoami", nil); res.IsError {
		t.Fatal("whoami failed before revocation")
	}
	h.auth.revoke("eva")
	if _, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "whoami"}); err == nil {
		t.Fatal("revoked token still works in an open session")
	}
	if _, err := s.ListTools(context.Background(), nil); err == nil {
		t.Fatal("revoked token can still list tools")
	}
}

func TestMCPToolListPerIdentity(t *testing.T) {
	h := newHub()
	srv := serve(t, NewPrivate(h.deps))
	all := "home_read,memory_save,memory_search,memory_update,task_create,task_get,task_list,whoami"
	for token, want := range map[string]string{
		"adam":       all,
		"accountant": all, // the work tool does not exist outside the work realm
		"voice":      "home_read,memory_search,whoami",
		"child":      "memory_save,memory_search,whoami",
		"narrow":     "memory_search,whoami",
	} {
		s := connect(t, srv.URL, token)
		res, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
			a := tool.Annotations
			if a == nil || tool.Title == "" || a.DestructiveHint == nil || a.OpenWorldHint == nil {
				t.Errorf("%s: missing title or annotations", tool.Name)
			}
		}
		if got := strings.Join(toolNames(names), ","); got != want {
			t.Errorf("%s: tools %s, want %s", token, got, want)
		}
		if res.CacheScope != "private" {
			t.Errorf("%s: tool list cache scope %q", token, res.CacheScope)
		}
	}

	// A tool that is not offered cannot be called either.
	voice := connect(t, srv.URL, "voice")
	for _, tool := range []string{"task_list", "memory_save"} {
		res, err := voice.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{}})
		if err == nil && !res.IsError {
			t.Errorf("voice could call %s", tool)
		}
	}
	instr := voice.InitializeResult().Instructions
	if strings.Contains(instr, "task_") || !strings.Contains(instr, "mikrofon") {
		t.Errorf("voice instructions: %s", instr)
	}
}

// A part of the Hub that is switched off offers no tool and no task type.
func TestMCPHiddenParts(t *testing.T) {
	h := newHub()
	parts := domain.Parts{}
	h.deps.MCP = mcpapi.New(mcpapi.Config{Version: "test", Tasks: h.tasks, Memories: h.memories, Home: fakeHome{},
		Parts: func() domain.Parts { return parts }})
	srv := serve(t, NewPrivate(h.deps))
	list := func() (names []string, schema string) {
		t.Helper()
		res, err := connect(t, srv.URL, "adam").ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
			if tool.Name == "task_create" {
				raw, err := json.Marshal(tool.InputSchema)
				if err != nil {
					t.Fatal(err)
				}
				schema = string(raw)
			}
		}
		return names, schema
	}
	names, schema := list()
	if slices.Contains(names, "home_read") || strings.Contains(schema, `"ha.propose_change","text`) ||
		!strings.Contains(schema, `"enum":["text.summarize"]`) {
		t.Fatal(names, schema)
	}
	if _, who := call(t, connect(t, srv.URL, "adam"), "whoami", nil); strings.Contains(who, "home_read") {
		t.Error("whoami offers a hidden tool", who)
	}
	// Switched on again, without a restart.
	parts = domain.AllParts
	if names, schema = list(); !slices.Contains(names, "home_read") || !strings.Contains(schema, "code.propose_change") {
		t.Fatal(names, schema)
	}
}

func TestMCPWorkRealm(t *testing.T) {
	h := newHub()
	h.deps.MCP = mcpapi.New(mcpapi.Config{Version: "test", Tasks: h.tasks, WorkInvoices: fakeInvoices{}})
	h.deps.WorkInvoices = fakeInvoices{}
	srv := serve(t, NewWork(h.deps))
	for token, want := range map[string]string{
		"accountant": "task_create,task_get,task_list,whoami,work_invoice_summary",
		"adam":       "whoami", // adult profile, but no work grant
		"child":      "whoami",
	} {
		res, err := connect(t, srv.URL, token).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, tool := range res.Tools {
			names = append(names, tool.Name)
		}
		if got := strings.Join(toolNames(names), ","); got != want {
			t.Errorf("%s: %s, want %s", token, got, want)
		}
	}
	_, out := call(t, connect(t, srv.URL, "accountant"), "work_invoice_summary", map[string]any{"as_of": "2026-06-30"})
	if !strings.Contains(out, "CZK: 100.00") || !strings.Contains(out, "DEMO") {
		t.Errorf("summary: %s", out)
	}
	for token, status := range map[string]int{"accountant": 200, "adam": 403, "child": 403} {
		if rec := do(NewWork(h.deps), "GET", "/v1/work-invoices/summary", token, ""); rec.Code != status {
			t.Errorf("%s REST summary: %d, want %d", token, rec.Code, status)
		}
	}
}

func TestMCPArgumentsCannotChangeIdentity(t *testing.T) {
	h := newHub()
	srv := serve(t, NewPrivate(h.deps))
	s := connect(t, srv.URL, "eva")
	for tool, args := range map[string]map[string]any{
		"whoami":        {"user_id": "p-adam"},
		"memory_search": {"user_id": "p-adam"},
		"memory_save":   {"text": "x", "user_id": "p-adam"},
		"task_create":   {"type": "text.summarize", "space": "private", "instruction": "x", "idempotency_key": "k", "user_id": "p-adam"},
	} {
		res, out := call(t, s, tool, args)
		if !res.IsError || !strings.Contains(out, "invalid_request") {
			t.Errorf("%s accepted user_id: %s", tool, out)
		}
	}
	if len(h.memories.items) != 0 || len(h.tasks.items) != 0 {
		t.Error("a rejected call wrote data")
	}
}

func TestMCPResultsAndErrors(t *testing.T) {
	h := newHub()
	srv := serve(t, NewPrivate(h.deps))
	s := connect(t, srv.URL, "adam")

	_, out := call(t, s, "memory_save", map[string]any{"text": "Sobotní výlet", "space": "family"})
	for _, want := range []string{"Uloženo", "ID m1", "Uvidí: Adam"} {
		if !strings.Contains(out, want) {
			t.Errorf("save lacks %q: %s", want, out)
		}
	}

	args := map[string]any{"type": "ha.propose_change", "space": "home", "instruction": "Uprav ohřev", "idempotency_key": "k1"}
	_, out = call(t, s, "task_create", args)
	for _, want := range []string{`"id":"t1"`, `"state":"queued"`, `"detail_path":"/tasks/t1"`, `"created":true`} {
		if !strings.Contains(out, want) {
			t.Errorf("task_create lacks %s: %s", want, out)
		}
	}
	if _, out = call(t, s, "task_create", args); !strings.Contains(out, `"created":false`) || !strings.Contains(out, `"id":"t1"`) {
		t.Errorf("repeat: %s", out)
	}
	args["instruction"] = "jiné"
	if res, out := call(t, s, "task_create", args); !res.IsError || !strings.Contains(out, "idempotency_conflict") {
		t.Errorf("conflict: %s", out)
	}
	if _, out = call(t, s, "task_get", map[string]any{"id": "t1"}); strings.Contains(out, "secret file content") || !strings.Contains(out, "Úprava ohřevu") {
		t.Errorf("task_get: %s", out)
	}
	if res, out := call(t, connect(t, srv.URL, "eva"), "task_get", map[string]any{"id": "t1"}); !res.IsError || !strings.Contains(out, "not_found") {
		t.Errorf("foreign task: %s", out)
	}

	_, out = call(t, s, "home_read", map[string]any{"alias": "battery"})
	for _, want := range []string{`"measured_at_utc":"2026-07-01T10:00:00Z"`, `"measured_at_local":"2026-07-01T12:00:00+02:00"`, `"stale":true`, "stará hodnota", "DEMO"} {
		if !strings.Contains(out, want) {
			t.Errorf("home_read lacks %q: %s", want, out)
		}
	}
	if _, out = call(t, s, "home_read", nil); !strings.Contains(out, "battery") {
		t.Errorf("aliases: %s", out)
	}

	for tool, args := range map[string]map[string]any{
		"memory_search": {"limit": 500},
		"task_list":     {"state": "hotovo"},
		"task_create":   {"type": "rm.rf", "space": "home", "instruction": "x", "idempotency_key": "k"},
		"memory_save":   {"text": "  "},
	} {
		if res, out := call(t, s, tool, args); !res.IsError || !strings.Contains(out, "invalid_request") {
			t.Errorf("%s %v: %s", tool, args, out)
		}
	}
	if res, out := call(t, s, "memory_update", map[string]any{"id": "m1", "version": 1, "voice_allowed": true}); !res.IsError || !strings.Contains(out, "forbidden") {
		t.Errorf("voice widening: %s", out)
	}
	if res, out := call(t, s, "memory_update", map[string]any{"id": "m1", "version": 1, "voice_allowed": false}); res.IsError {
		t.Errorf("voice narrowing: %s", out)
	}

	h.memories.err = domain.ErrVersionConflict
	if res, out := call(t, s, "memory_update", map[string]any{"id": "m1", "version": 1, "text": "y"}); !res.IsError || !strings.Contains(out, "version_conflict") {
		t.Errorf("version conflict: %s", out)
	}
	h.memories.err = context.Canceled
	if _, out := call(t, s, "memory_search", nil); !strings.Contains(out, "unavailable") {
		t.Errorf("canceled: %s", out)
	}
	h.memories.err = errorString("password=hunter2")
	if _, out := call(t, s, "memory_search", nil); !strings.Contains(out, "internal") || strings.Contains(out, "hunter2") {
		t.Errorf("internal error leaked: %s", out)
	}
}

type errorString string

func (e errorString) Error() string { return string(e) }

// The curl examples rely on single requests without a handshake.
func TestMCPPlainRequests(t *testing.T) {
	private := NewPrivate(newHub().deps)
	post := func(body string) *httptest.ResponseRecorder {
		req := request("POST", "/mcp", "adam", body)
		req.Header.Set("Accept", "application/json, text/event-stream")
		return run(private, req)
	}
	rec := post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"whoami"}}`)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || !strings.Contains(rec.Body.String(), "p-adam") {
		t.Errorf("call: %d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	if rec.Header().Get("Mcp-Session-Id") != "" {
		t.Error("stateless server created a session")
	}
	if rec := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`); rec.Code != 202 {
		t.Errorf("notification: %d", rec.Code)
	}
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_save","arguments":{"text":"` + strings.Repeat("a", 300<<10) + `"}}}`
	if rec := post(big); rec.Code != 413 {
		t.Errorf("oversized: %d", rec.Code)
	}
}
