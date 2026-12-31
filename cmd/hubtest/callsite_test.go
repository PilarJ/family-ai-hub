package main

// The tests here run the whole calling code, not only its helpers: each one
// fails when the helper is left in place but no longer used.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Switching to the second applier keeps what the first one did.
func TestFakeHANextKeepsFirstApplier(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	watch, err := newWatcher(dir)
	if err != nil {
		watch = &watcher{} // without inotify no writes are seen; the rest works
	}
	f := &fakeHA{target: root, watch: watch}
	if err := f.reset(""); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(f.routes())
	defer srv.Close()
	fake := fakeClient{srv.URL}
	call := func(path string) {
		t.Helper()
		if _, err := fake.do(t.Context(), "POST", path, ""); err != nil {
			t.Fatal(err)
		}
	}
	call("/api/services/automation/reload")
	f.mu.Lock()
	f.st.Procs[0].Writes["automations.yaml"]++
	f.mu.Unlock()
	call("/control/next")
	call("/api/services/script/reload")
	st, err := fake.state(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	first, second := st.Procs[0], st.Procs[1]
	if first.Reloads["automation"] != 1 || first.Writes["automations.yaml"] != 1 ||
		second.Reloads["script"] != 1 || second.Reloads["automation"] != 0 {
		t.Fatalf("first %+v, second %+v", first, second)
	}
}

// fakeTool answers with a structured value, or with an error code.
func fakeTool(s *mcp.Server, name string, answer func(args map[string]any) (value any, code string)) {
	s.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}},
		func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var args map[string]any
			_ = json.Unmarshal(req.Params.Arguments, &args)
			value, code := answer(args)
			if code != "" {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"code":"` + code + `"}`}}}, nil
			}
			return &mcp.CallToolResult{StructuredContent: value}, nil
		})
}

func resultStatus(t *testing.T, lines []byte, part string) string {
	t.Helper()
	for line := range strings.Lines(string(lines)) {
		var res Result
		if err := json.Unmarshal([]byte(line), &res); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Name, part) {
			return res.Status
		}
	}
	return "missing"
}

// The local Home Assistant step of A17 judges the value it reads.
func TestLocalOpsJudgesHomeReading(t *testing.T) {
	for name, c := range map[string]struct {
		change func(map[string]any)
		want   string
	}{
		"current":      {func(map[string]any) {}, "pass"},
		"stale":        {func(r map[string]any) { r["stale"] = true }, "fail"},
		"made up data": {func(r map[string]any) { r["demo"] = true }, "fail"},
		"no time":      {func(r map[string]any) { delete(r, "measured_at") }, "fail"},
	} {
		now := time.Now().UTC().Format(time.RFC3339)
		reading := map[string]any{"alias": "baterie", "value": "54", "measured_at": now, "fetched_at": now}
		c.change(reading)
		server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
		fakeTool(server, "whoami", func(map[string]any) (any, string) { return map[string]any{"name": "adam"}, "" })
		fakeTool(server, "home_read", func(args map[string]any) (any, string) {
			if args["alias"] == nil {
				return map[string]any{"items": []any{map[string]any{"alias": "baterie"}}}, ""
			}
			return reading, ""
		})
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		var lines bytes.Buffer
		localOps(t.Context(), &reporter{out: &lines}, srv.URL, Account{PAT: "t"}, true, "")
		srv.Close()
		if got := resultStatus(t, lines.Bytes(), "read of Home Assistant"); got != c.want {
			t.Errorf("%s: %s, want %s\n%s", name, got, c.want, lines.String())
		}
	}
}

// a05Hub imitates just enough of the Hub for the whole A05 scenario. fault
// breaks the call of one forbidden tool in the given way.
func a05Hub(fault string) *httptest.Server {
	accounts := map[string]string{"kid-token": "matysek", "voice-token": "mikrofon"}
	tools := map[string][]string{"kid-token": profileTools["kid"], "voice-token": profileTools["voice"]}
	servers := map[string]*mcp.Server{}
	for token, name := range accounts {
		s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
		fakeTool(s, "whoami", func(args map[string]any) (any, string) {
			if args["user_id"] != nil {
				return nil, "invalid_request"
			}
			return map[string]any{"name": name}, ""
		})
		for _, tool := range tools[token] {
			if tool == "whoami" {
				continue // has its own above
			}
			fakeTool(s, tool, func(args map[string]any) (any, string) {
				switch space, _ := args["space"].(string); {
				case args["user_id"] != nil:
					return nil, "invalid_request"
				case strings.HasPrefix(space, "private:"):
					return nil, "not_found"
				}
				return map[string]any{}, ""
			})
		}
		if fault == "argument error" {
			s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok && p.Name == "task_get" {
						return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: `{"code":"invalid_request"}`}}}, nil
					}
					return next(ctx, method, req)
				}
			})
		}
		servers[token] = s
	}
	token := func(r *http.Request) string { return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") }
	transport := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return servers[token(r)] }, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if fault == "transport" && bytes.Contains(raw, []byte(`"name":"task_create"`)) {
			http.Error(w, "spojení přerušeno", http.StatusBadGateway)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		transport.ServeHTTP(w, r)
	})
	answer := func(w http.ResponseWriter, status int, body string) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
	refuse := func(w http.ResponseWriter, status int, code string) {
		answer(w, status, `{"error":{"code":"`+code+`"}}`)
	}
	owner := func(r *http.Request) bool { return token(r) == "adam-token" }
	mux.HandleFunc("POST /v1/memories", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, 201, `{"id":"secret-memory","version":1}`)
	})
	mux.HandleFunc("GET /v1/memories", func(w http.ResponseWriter, _ *http.Request) { answer(w, 200, `{"items":[]}`) })
	mux.HandleFunc("GET /v1/memories/{id}", func(w http.ResponseWriter, _ *http.Request) { refuse(w, 404, "not_found") })
	mux.HandleFunc("POST /v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		if owner(r) {
			answer(w, 202, `{"id":"home-task"}`)
			return
		}
		refuse(w, 403, "forbidden")
	})
	mux.HandleFunc("GET /v1/tasks", func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "forbidden") })
	mux.HandleFunc("GET /v1/tasks/{id}", func(w http.ResponseWriter, _ *http.Request) { refuse(w, 403, "forbidden") })
	mux.HandleFunc("GET /v1/work-invoices/summary", func(w http.ResponseWriter, _ *http.Request) { refuse(w, 404, "not_found") })
	mux.HandleFunc("GET /v1/me", func(w http.ResponseWriter, _ *http.Request) { answer(w, 200, `{"id":"adam-id","name":"adam"}`) })
	return httptest.NewServer(mux)
}

// A05 accepts a forbidden tool only as refused; a broken call proves nothing.
func TestA05RefusalAtCallSite(t *testing.T) {
	for _, fault := range []string{"", "transport", "argument error"} {
		srv := a05Hub(fault)
		env := &Env{BaseURL: srv.URL, Accounts: map[string]Account{
			"adam": {Name: "adam", PAT: "adam-token"}, "kid": {Name: "matysek", PAT: "kid-token"},
			"voice": {Name: "mikrofon", PAT: "voice-token"},
		}}
		var lines bytes.Buffer
		r := &reporter{out: &lines}
		a05(t.Context(), r, env)
		srv.Close()
		for _, profile := range []string{"child profile: selected tools only", "shared microphone: selected tools only"} {
			want := "pass"
			if fault != "" {
				want = "fail"
			}
			if got := resultStatus(t, lines.Bytes(), profile); got != want {
				t.Errorf("fault %q, %s: %s\n%s", fault, profile, got, lines.String())
			}
		}
		if fault == "" && r.failed != 0 {
			t.Errorf("a healthy Hub fails: %s", lines.String())
		}
	}
}
