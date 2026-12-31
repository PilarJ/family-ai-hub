package calendar_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/mcpapi"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Every operation once through a real MCP client.
func TestMCPClient(t *testing.T) {
	w := famtest.New(t, catalog)
	h := mcpapi.New(mcpapi.Config{Version: "test", Modules: w.Runner})
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(rw, r.WithContext(domain.WithIdentity(r.Context(), w.IDs["adam"])))
	}))
	defer srv.Close()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	call := func(name string, a args) map[string]any {
		t.Helper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: a})
		if err != nil || res.IsError {
			raw, _ := json.Marshal(res)
			t.Fatalf("%s: %v %s", name, err, raw)
		}
		out, _ := res.StructuredContent.(map[string]any)
		return out
	}
	cal := call("calendar_create", args{"name": "Sport", "space": "family"})
	call("calendar_update", args{"id": cal["id"], "version": cal["version"], "note": "kroužky"})
	call("calendar_list", args{})
	ev := call("event_create", args{"title": "Zápas", "start": "2026-12-31T10:00", "calendar": cal["id"]})
	call("event_list", args{"days": 3})
	got := call("event_get", args{"id": ev["id"]})
	changed := call("event_update", args{"id": ev["id"], "version": got["version"], "start": "2026-12-31T11:00"})
	call("event_cancel", args{"id": ev["id"], "version": changed["version"]})
}

func TestVoiceAndConcurrentBlock(t *testing.T) {
	w := famtest.New(t, catalog)
	w.Refused("hlas", "event_create", args{"title": "x", "start": "2027-01-01"}, domain.ErrForbidden)
	task := famtest.Do[struct {
		ID string `json:"id"`
	}](w, "adam", "todo_create", args{"title": "Daně", "due": "2027-01-02T10:00"})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, _ := json.Marshal(args{"todo_id": task.ID})
			_, _ = w.Runner.Do(ctx, w.IDs["adam"], "event_create", raw)
		}()
	}
	wg.Wait()
	if n := len(famtest.Do[calendar.List](w, "adam", "event_list", args{"from": "2027-01-02"}).Items); n != 1 {
		t.Errorf("%d blocks for one task", n)
	}
}
