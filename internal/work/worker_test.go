package work_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/mcpapi"
	"familyhub/internal/tasks"
	"familyhub/internal/work"
	"familyhub/internal/worker"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func call(t *testing.T, url, token, method, path, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := (&http.Client{Transport: bearer(token)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var raw json.RawMessage
	_ = json.NewDecoder(res.Body).Decode(&raw)
	return res.StatusCode, raw
}

// The whole company path over real PostgreSQL: an account orders the overview
// over REST and MCP, the worker takes it from the queue over /v1/work/*, reads
// the adapter and the stored sums match the control totals. The installation is
// not a demo; the reference adapter's mark alone makes the results simulated.
func TestCompanyWorkerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := dbtest.New(t)
	accounts := identity.New(pool)
	queue := tasks.New(tasks.Config{Pool: pool, WorkRealm: true})

	data, err := work.LoadData("")
	if err != nil {
		t.Fatal(err)
	}
	adapterHandler, err := work.NewAdapter(data, "adapter-key-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	adapter := httptest.NewServer(adapterHandler)
	defer adapter.Close()
	invoices, err := work.NewHTTPClient(adapter.URL, "adapter-key-0123456789")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	url := "http://" + server.Listener.Addr().String()
	server.Config.Handler = httpapi.NewWork(httpapi.Deps{Auth: accounts, Tasks: queue, Work: queue,
		WorkInvoices: invoices, BaseURL: url, Audience: domain.AudiencePrivate,
		MCP: mcpapi.New(mcpapi.Config{Version: "test", Tasks: queue, WorkInvoices: invoices})})
	server.Start()
	defer server.Close()

	pat := func(name string, grant bool) string {
		if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: name, DisplayName: name, Profile: domain.ProfileAdult}); err != nil {
			t.Fatal(err)
		}
		if grant {
			if err := accounts.Grant(ctx, nil, name, "work", domain.RoleWorkReader); err != nil {
				t.Fatal(err)
			}
		}
		token, _, err := accounts.CreatePAT(ctx, nil, name, "test")
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	accountant, outsider := pat("ucetni", true), pat("cizi", false)

	create := func(token, date, key string) (int, domain.Task) {
		status, raw := call(t, url, token, "POST", "/v1/tasks",
			`{"type":"work.invoice_summary","space":"work","instruction":"`+date+`","idempotency_key":"`+key+`"}`)
		var task domain.Task
		_ = json.Unmarshal(raw, &task)
		return status, task
	}
	get := func(id string) domain.Task {
		status, raw := call(t, url, accountant, "GET", "/v1/tasks/"+id, "")
		var task domain.Task
		if status != 200 || json.Unmarshal(raw, &task) != nil {
			t.Fatalf("get %s: %d %s", id, status, raw)
		}
		return task
	}

	if status, _ := create(accountant, "31. 12. 2026", "bad"); status != 400 {
		t.Errorf("instruction that is not a date: %d", status)
	}
	if status, _ := create(outsider, "2026-12-31", "x"); status != 403 {
		t.Errorf("account without the work grant: %d", status)
	}
	for _, typ := range []string{domain.TaskTextSummarize, domain.TaskHAPropose, domain.TaskCodePropose} {
		status, raw := call(t, url, accountant, "POST", "/v1/tasks",
			`{"type":"`+typ+`","space":"work","instruction":"x","idempotency_key":"f-`+typ+`"}`)
		if status != 400 {
			t.Errorf("company realm accepted %s: %d %s", typ, status, raw)
		}
	}
	status, waiting := create(accountant, "2026-12-31", "rest")
	if status != 202 || waiting.State != domain.StateQueued {
		t.Fatalf("create: %d %+v", status, waiting)
	}
	// No worker yet: the task waits, the synchronous overview works.
	if got := get(waiting.ID); got.State != domain.StateQueued || got.StateNote == "" {
		t.Errorf("without a worker: %s %q", got.State, got.StateNote)
	}
	if status, _ := call(t, url, accountant, "GET", "/v1/work-invoices/summary?as_of=2026-12-31", ""); status != 200 {
		t.Errorf("synchronous summary without a worker: %d", status)
	}

	client, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: url + "/mcp", HTTPClient: &http.Client{Transport: bearer(accountant)}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var text string // the text answer of the last tool call
	tool := func(name string, args map[string]any) (bool, []byte) {
		res, err := client.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		text = res.Content[0].(*mcp.TextContent).Text
		return res.IsError, raw
	}
	failed, raw := tool("task_create", map[string]any{"type": "work.invoice_summary", "space": "work",
		"instruction": "2026-06-30", "idempotency_key": "mcp"})
	var viaMCP struct{ ID string }
	if failed || json.Unmarshal(raw, &viaMCP) != nil || viaMCP.ID == "" {
		t.Fatalf("MCP task_create: %s", raw)
	}

	nodeToken := "hubn_0123456789abcdef0123456789abcdef"
	if err := queue.EnsureWorkNode(ctx, nodeToken); err != nil {
		t.Fatal(err)
	}
	hub, err := worker.NewClient(url, nodeToken)
	if err != nil {
		t.Fatal(err)
	}
	loop := &worker.Loop{Client: hub, Handler: work.Handler(invoices), Engine: domain.EngineLocal, Idle: 20 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- loop.Run(ctx) }()
	defer func() { cancel(); <-done }()

	raw, err = os.ReadFile("../../config/work/expected.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected struct {
		Cases []struct {
			AsOf       string               `json:"as_of"`
			Currencies []work.CurrencyTotal `json:"currencies"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &expected); err != nil || len(expected.Cases) == 0 {
		t.Fatalf("expected.json: %v", err)
	}
	ids := map[string]string{"2026-12-31": waiting.ID, "2026-06-30": viaMCP.ID}
	for _, c := range expected.Cases {
		id, ok := ids[c.AsOf]
		if !ok {
			var task domain.Task
			_, task = create(accountant, c.AsOf, "case-"+c.AsOf)
			id = task.ID
		}
		task := get(id)
		for deadline := time.Now().Add(20 * time.Second); task.State != domain.StateVerified && time.Now().Before(deadline); task = get(id) {
			time.Sleep(20 * time.Millisecond)
		}
		if task.State != domain.StateVerified || task.Result == nil {
			t.Fatalf("%s: state %s %s", c.AsOf, task.State, task.ErrorMessage)
		}
		if !task.Demo || !task.Result.Demo {
			t.Errorf("%s: simulated source lost: task demo %v, result demo %v", c.AsOf, task.Demo, task.Result.Demo)
		}
		var got work.Summary
		if err := json.Unmarshal(task.Result.Output, &got); err != nil {
			t.Fatal(err)
		}
		if got.AsOf != c.AsOf || !reflect.DeepEqual(got.Currencies, c.Currencies) {
			t.Errorf("%s: %+v, want %+v", c.AsOf, got, c.Currencies)
		}
	}
	if failed, raw := tool("task_get", map[string]any{"id": viaMCP.ID}); failed || !strings.Contains(string(raw), `"20570.80"`) {
		t.Errorf("MCP task_get: %s", raw)
	}
	var got domain.Task
	_, raw = tool("task_get", map[string]any{"id": viaMCP.ID})
	if err := json.Unmarshal(raw, &got); err != nil || !got.Demo || got.Result == nil || !got.Result.Demo || !strings.Contains(text, "DEMO") {
		t.Errorf("MCP task_get hides the simulated source: %s %q", raw, text)
	}
	if failed, raw := tool("task_list", map[string]any{}); failed || !strings.Contains(string(raw), viaMCP.ID) ||
		strings.Contains(string(raw), `"demo":false`) || !strings.Contains(text, "DEMO") {
		t.Errorf("MCP task_list: %s %q", raw, text)
	}
	_, raw = tool("task_create", map[string]any{"type": "work.invoice_summary", "space": "work",
		"instruction": "2026-06-30", "idempotency_key": "mcp"})
	if !strings.Contains(string(raw), `"demo":true`) || !strings.Contains(text, "DEMO") {
		t.Errorf("MCP repeat of a finished task: %s %q", raw, text)
	}
	// Losing the grant takes the results away.
	if status, _ := call(t, url, outsider, "GET", "/v1/tasks/"+viaMCP.ID, ""); status != 403 {
		t.Errorf("outsider reads a result: %d", status)
	}
	if err := accounts.RevokeGrant(ctx, nil, "ucetni", "work"); err != nil {
		t.Fatal(err)
	}
	if status, raw := call(t, url, accountant, "GET", "/v1/tasks/"+viaMCP.ID, ""); status != 403 {
		t.Errorf("revoked account reads a result: %d %s", status, raw)
	}
}

// The stand-in worker may run beside a hub that is not a demo, so it marks its
// own results.
func TestSimulatorMarksItsResults(t *testing.T) {
	res := (&worker.Simulator{}).Handle(t.Context(), &domain.Assignment{Operation: domain.OpPropose,
		Type: domain.TaskTextSummarize, Instruction: "Jedna dvě tři"}, nil)
	if res.Outcome != domain.OutcomeCompleted || !res.Demo {
		t.Errorf("%+v", res)
	}
}
