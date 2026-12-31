package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

const base = "https://hub.example.test"

func request(method, path, token, body string) *http.Request {
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, base+path, r)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func run(h http.Handler, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func do(h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	return run(h, request(method, path, token, body))
}

func code(rec *httptest.ResponseRecorder) string {
	var body ErrorBody
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return body.Error.Code
}

func stubRoutes(patterns ...string) func(*http.ServeMux) {
	return func(mux *http.ServeMux) {
		for _, p := range patterns {
			mux.HandleFunc(p, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "stub "+p) })
		}
	}
}

func withStubs(d Deps) Deps {
	d.OAuthRoutes = stubRoutes("/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp",
		"/.well-known/openid-configuration", "POST /oauth/token", "GET /oauth/authorize")
	d.UIRoutes = stubRoutes("GET /{$}", "GET /login", "GET /admin", "GET /approve/{token}")
	return d
}

func TestPublicAllowlist(t *testing.T) {
	d := withStubs(newHub().deps)
	d.Audience = domain.AudiencePublic
	public := NewPublic(d)

	allowed := []struct{ method, path string }{
		{"GET", "/.well-known/oauth-authorization-server"},
		{"GET", "/.well-known/oauth-protected-resource/mcp"},
		{"GET", "/.well-known/openid-configuration"},
		{"POST", "/oauth/token"},
		{"GET", "/oauth/authorize?client_id=x&redirect_uri=https%3A%2F%2Fclaude.ai%2Fcb"},
		{"GET", "/static/style.css"},
		{"GET", "/static/favicon.svg"},
	}
	for _, c := range allowed {
		if rec := do(public, c.method, c.path, "", ""); rec.Code != 200 {
			t.Errorf("%s %s: %d, want 200", c.method, c.path, rec.Code)
		}
	}
	if rec := do(public, "POST", "/mcp", "", "{}"); rec.Code != 401 {
		t.Errorf("/mcp without token: %d", rec.Code)
	}

	denied := []string{
		"/", "/login", "/admin", "/settings", "/settings/update", "/settings/parts", "/search", "/search/save", "/static/search.js", "/approve/x", "/healthz", "/readyz", "/metrics",
		"/v1", "/v1/me", "/v1/memories", "/v1/export", "/v1/work/claim",
		"//v1/me", "//mcp", "/mcp/", "/mcp/../v1/me", "/oauth/../v1/me", "/oauth/..%2Fv1%2Fme",
		"/oauth/%2e%2e/admin", "/%6Dcp", "/v1%2Fme", "/oauth%2Ftoken", "/static/", "/static/x.css",
		"/static/../admin", "/.well-known/other", "/oauth", "/oauth/", "/MCP",
	}
	for _, path := range denied {
		for _, method := range []string{"GET", "POST", "DELETE"} {
			rec := do(public, method, path, "adam", "{}")
			if rec.Code != 404 {
				t.Errorf("%s %s: %d %q, want 404", method, path, rec.Code, rec.Body.String())
			}
		}
	}
	if rec := do(public, "POST", "/static/style.css", "", ""); rec.Code != 404 {
		t.Errorf("POST style.css: %d", rec.Code)
	}
}

func TestUnauthorizedMCPPointsToMetadata(t *testing.T) {
	private := NewPrivate(newHub().deps)
	want := `Bearer resource_metadata="https://hub.example.test/.well-known/oauth-protected-resource/mcp"`
	rec := do(private, "POST", "/mcp", "", "{}")
	if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != want {
		t.Errorf("no token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	rec = do(private, "POST", "/mcp", "bogus", "{}")
	if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != want+`, error="invalid_token"` {
		t.Errorf("bad token: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

func TestHostAndOrigin(t *testing.T) {
	d := newHub().deps
	private := NewPrivate(d)
	for host, status := range map[string]int{
		"hub.example.test": 200, "localhost:8480": 200, "127.0.0.1:8080": 200, "[::1]:8080": 200, "api:8080": 200,
		"evil.example": 421, "hub.example.test.evil.example": 421, "192.168.1.10:8080": 421, "hub.example.test:9999": 200,
	} {
		req := request("GET", "/v1/me", "adam", "")
		req.Host = host
		got := run(private, req).Code
		if got != status {
			t.Errorf("Host %s: %d, want %d", host, got, status)
		}
	}
	for origin, allowed := range map[string]bool{
		"": true, base: true, "http://localhost:3000": true,
		"https://evil.example": false, "null": false, "http://hub.example.test": false,
	} {
		req := request("POST", "/mcp", "adam", "{}")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if got := run(private, req).Code; (got != 403) != allowed {
			t.Errorf("Origin %q: %d", origin, got)
		}
	}
	d.Audience = domain.AudiencePublic
	req := request("POST", "/mcp", "adam", "{}")
	req.Header.Set("Origin", "http://localhost:3000")
	if got := run(NewPublic(d), req).Code; got != 403 {
		t.Errorf("loopback origin on public: %d", got)
	}
}

func TestRESTPermissionsAndValidation(t *testing.T) {
	h := newHub()
	private := NewPrivate(h.deps)
	task := `{"type":"text.summarize","space":"private","instruction":"shrň","idempotency_key":"k"}`
	cases := []struct {
		name, method, path, token, body string
		status                          int
		code                            string
	}{
		{"no token", "GET", "/v1/me", "", "", 401, "unauthorized"},
		{"node token on user route", "GET", "/v1/me", "node-token", "", 401, "unauthorized"},
		{"user token on node route", "POST", "/v1/work/claim", "adam", `{}`, 401, "unauthorized"},
		{"voice tasks", "GET", "/v1/tasks", "voice", "", 403, "forbidden"},
		{"voice save", "POST", "/v1/memories", "voice", `{"text":"x"}`, 403, "forbidden"},
		{"child task", "POST", "/v1/tasks", "child", task, 403, "forbidden"},
		{"child home", "GET", "/v1/home/entities/battery", "child", "", 403, "forbidden"},
		{"narrowed", "POST", "/v1/memories", "narrow", `{"text":"x"}`, 403, "forbidden"},
		{"unknown field", "POST", "/v1/memories", "adam", `{"text":"x","user_id":"p-eva"}`, 400, "invalid_request"},
		{"two values", "POST", "/v1/memories", "adam", `{"text":"x"}{}`, 400, "invalid_request"},
		{"not json", "POST", "/v1/memories", "adam", `text`, 400, "invalid_request"},
		{"too large", "POST", "/v1/memories", "adam", `{"text":"` + strings.Repeat("a", 70<<10) + `"}`, 413, "too_large"},
		{"unknown query", "GET", "/v1/memories?user_id=p-eva", "adam", "", 400, "invalid_request"},
		{"repeated query", "GET", "/v1/memories?space=a&space=b", "adam", "", 400, "invalid_request"},
		{"bad limit", "GET", "/v1/memories?limit=51", "adam", "", 400, "invalid_request"},
		{"bad state", "GET", "/v1/tasks?state=done", "adam", "", 400, "invalid_request"},
		{"unknown path", "GET", "/v1/nothing", "adam", "", 404, "not_found"},
		{"wrong method", "PUT", "/v1/memories", "adam", "", 405, "invalid_request"},
		{"work summary not here", "GET", "/v1/work-invoices/summary", "accountant", "", 404, "not_found"},
		{"bearer delete", "DELETE", "/v1/memories/m1?version=1", "adam", "", 403, "forbidden"},
		{"pat delete", "DELETE", "/v1/memories/m1?version=1", "eva", "", 403, "forbidden"},
		{"session delete", "DELETE", "/v1/memories/m1?version=1", "session", "", 204, ""},
		{"session delete without version", "DELETE", "/v1/memories/m1", "session", "", 400, "invalid_request"},
		{"bearer voice", "PATCH", "/v1/memories/m1", "adam", `{"version":1,"voice_allowed":true}`, 403, "forbidden"},
		{"session voice", "PATCH", "/v1/memories/m1", "session", `{"version":1,"voice_allowed":true}`, 200, ""},
		{"home", "GET", "/v1/home/entities/battery", "voice", "", 200, ""},
		{"unknown alias", "GET", "/v1/home/entities/door", "adam", "", 404, "not_found"},
		{"attachments", "GET", "/v1/memories/m1/attachments", "adam", "", 200, ""},
		{"events", "GET", "/v1/tasks/t1/events", "adam", "", 200, ""},
		{"cancel", "POST", "/v1/tasks/t1/cancel", "adam", "", 200, ""},
		{"claim", "POST", "/v1/work/claim", "node-token", `{"version":"1"}`, 200, ""},
		{"claim idle", "POST", "/v1/work/claim", "node-token", `{"version":"idle"}`, 204, ""},
		{"lease lost", "POST", "/v1/work/t1/heartbeat", "node-token", `{"lease_id":"x"}`, 409, "lease_lost"},
	}
	for _, c := range cases {
		rec := do(private, c.method, c.path, c.token, c.body)
		if rec.Code != c.status || code(rec) != c.code {
			t.Errorf("%s: %d %q %s, want %d %q", c.name, rec.Code, code(rec), rec.Body.String(), c.status, c.code)
		}
		if rec.Header().Get("X-Correlation-ID") == "" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s: missing headers", c.name)
		}
	}
	if len(h.memories.deleted) != 1 {
		t.Errorf("deletes: %v", h.memories.deleted)
	}

	form := request("POST", "/v1/memories", "adam", "text=x")
	form.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec := run(private, form); rec.Code != 415 {
		t.Errorf("form body: %d", rec.Code)
	}
	cookie := request("GET", "/v1/me", "", "")
	cookie.AddCookie(&http.Cookie{Name: "hub_session", Value: "session"})
	if rec := run(private, cookie); rec.Code != 401 {
		t.Errorf("cookie accepted by the API: %d", rec.Code)
	}
}

func TestRESTTaskCreateIsIdempotent(t *testing.T) {
	private := NewPrivate(newHub().deps)
	body := `{"type":"ha.propose_change","space":"home","instruction":"Uprav","idempotency_key":"demo-1"}`
	for i, status := range []int{202, 200} {
		rec := do(private, "POST", "/v1/tasks", "adam", body)
		var got TaskResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if rec.Code != status || got.ID != "t1" || got.State != domain.StateQueued || got.DetailPath != "/tasks/t1" ||
			got.Created != (i == 0) || rec.Header().Get("Location") != "/v1/tasks/t1" {
			t.Errorf("call %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	rec := do(private, "POST", "/v1/tasks", "adam", strings.Replace(body, "Uprav", "Jiné", 1))
	if rec.Code != 409 || code(rec) != "idempotency_conflict" {
		t.Errorf("conflict: %d %s", rec.Code, rec.Body.String())
	}
}

func TestAttachmentsAndExport(t *testing.T) {
	h := newHub()
	private := NewPrivate(h.deps)

	up := request("POST", "/v1/memories/m1/attachments?filename=a.txt", "adam", "obsah")
	up.Header.Set("Content-Type", "text/plain")
	if rec := run(private, up); rec.Code != 201 || rec.Header().Get("Location") != "/v1/attachments/a1" {
		t.Errorf("upload: %d %s", rec.Code, rec.Body.String())
	}
	for _, known := range []bool{true, false} {
		big := request("POST", "/v1/memories/m1/attachments?filename=a.bin", "adam", strings.Repeat("a", domain.MaxAttachmentBytes+1))
		big.Header.Set("Content-Type", "application/octet-stream")
		if !known {
			big.ContentLength = -1
		}
		if rec := run(private, big); rec.Code != 413 || code(rec) != "too_large" {
			t.Errorf("oversized upload (length known %v): %d %s", known, rec.Code, rec.Body.String())
		}
	}
	rec := do(private, "GET", "/v1/attachments/a1", "adam", "")
	if d := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(d, "attachment") ||
		!strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("download headers: %v", rec.Header())
	}

	h.memories.exportOut = "{\"id\":\"m1\"}\n"
	rec = do(private, "GET", "/v1/export", "adam", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/x-ndjson") || rec.Body.String() != h.memories.exportOut {
		t.Errorf("export: %d %s", rec.Code, rec.Body.String())
	}
	h.memories.exportOut, h.memories.exportErr = "", domain.ErrForbidden
	if rec := do(private, "GET", "/v1/export", "adam", ""); rec.Code != 403 {
		t.Errorf("export failing early: %d", rec.Code)
	}
	// A failure in the middle must break the connection, not end the file cleanly.
	h.memories.exportOut, h.memories.exportErr = "{}\n", domain.ErrUnavailable
	srv := serve(t, NewPrivate(h.deps))
	req, _ := http.NewRequest("GET", srv.URL+"/v1/export", nil)
	req.Header.Set("Authorization", "Bearer adam")
	res, err := http.DefaultClient.Do(req)
	if err == nil {
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
	}
	if err == nil {
		t.Error("truncated export looked complete")
	}
}

func TestWorkResultLimit(t *testing.T) {
	h := newHub()
	private := NewPrivate(h.deps)
	ok := `{"lease_id":"l","outcome":"completed","summary":"` + strings.Repeat("a", 3<<20) + `"}`
	if rec := do(private, "POST", "/v1/work/t1/result", "node-token", ok); rec.Code != 200 || h.queue.resultSize != 3<<20 {
		t.Errorf("3 MiB result: %d", rec.Code)
	}
	big := `{"lease_id":"l","outcome":"completed","summary":"` + strings.Repeat("a", 4<<20) + `"}`
	if rec := do(private, "POST", "/v1/work/t1/result", "node-token", big); rec.Code != 413 {
		t.Errorf("4 MiB result: %d", rec.Code)
	}
}

type panicking struct{ domain.Memories }

func (panicking) Search(context.Context, *domain.Identity, domain.MemoryQuery) (domain.MemoryPage, error) {
	panic("tajný text poznámky")
}

func TestLogsAndPanicsCarryNoContent(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(old)

	h := newHub()
	private := NewPrivate(h.deps)
	do(private, "GET", "/v1/memories?q=dárek", "adam", "")
	do(private, "POST", "/v1/memories", "adam", `{"text":"překvapení"}`)
	do(private, "GET", "/v1/memories/m1", "adam", "")

	h.deps.Memories = panicking{}
	rec := do(NewPrivate(h.deps), "GET", "/v1/memories", "adam", "")
	if rec.Code != 500 || code(rec) != "internal" {
		t.Errorf("panic: %d %s", rec.Code, rec.Body.String())
	}
	out := log.String()
	for _, secret := range []string{"dárek", "překvapení", "tajný", "Bearer", "/v1/memories/m1"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q", secret)
		}
	}
	for _, want := range []string{`"route":"GET /v1/memories/{id}"`, `"principal":"p-adam"`, `"status":201`} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %s:\n%s", want, out)
		}
	}
}

func TestOpsEndpoints(t *testing.T) {
	d := newHub().deps
	ready := error(nil)
	d.Ping = func(context.Context) error { return ready }
	private := NewPrivate(d)
	if rec := do(private, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Errorf("healthz: %d", rec.Code)
	}
	if rec := do(private, "GET", "/readyz", "", ""); rec.Code != 200 {
		t.Errorf("readyz: %d", rec.Code)
	}
	ready = domain.ErrUnavailable
	if rec := do(private, "GET", "/readyz", "", ""); rec.Code != 503 {
		t.Errorf("readyz down: %d", rec.Code)
	}
	for _, token := range []string{"", "adam", "wrong"} {
		if rec := do(private, "GET", "/metrics", token, ""); rec.Code != 401 {
			t.Errorf("metrics with %q: %d", token, rec.Code)
		}
	}
	rec := do(private, "GET", "/metrics", "metrics-secret", "")
	for _, want := range []string{"go_goroutines ", `hubd_http_requests_total{route="GET /healthz",code="200"} 1`, "hubd_http_request_duration_seconds_bucket"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("metrics lack %q:\n%s", want, rec.Body.String())
		}
	}
	d.MetricsToken = ""
	if rec := do(NewPrivate(d), "GET", "/metrics", "", ""); rec.Code != 401 {
		t.Errorf("metrics without configured token: %d", rec.Code)
	}
	health := NewHealth(d.Ping, "v")
	if rec := do(health, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Errorf("health listener: %d", rec.Code)
	}
}

func TestConcurrencyLimit(t *testing.T) {
	s := newServer(newHub().deps)
	s.slots = make(chan struct{}, 1)
	s.slots <- struct{}{} // the only slot is taken
	h := s.wrap(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	if rec := do(h, "GET", "/v1/me", "", ""); rec.Code != 503 || rec.Header().Get("Retry-After") == "" {
		t.Errorf("saturated: %d", rec.Code)
	}
	if rec := do(h, "GET", "/healthz", "", ""); rec.Code != 200 {
		t.Errorf("health while saturated: %d", rec.Code)
	}
}

func TestWorkListener(t *testing.T) {
	d := withStubs(newHub().deps)
	d.WorkInvoices = fakeInvoices{}
	h := NewWork(d)
	for path, status := range map[string]int{
		"/login": 200, "/oauth/authorize": 200, "/healthz": 200, "/readyz": 200,
		"/": 200, "/admin": 404, "/metrics": 404, "/v1/memories": 404,
	} {
		if rec := do(h, "GET", path, "accountant", ""); rec.Code != status {
			t.Errorf("%s: %d, want %d", path, rec.Code, status)
		}
	}
	// Where a login and an accepted invitation lead to.
	if rec := do(h, "GET", "/", "", ""); !strings.Contains(rec.Body.String(), "/mcp") {
		t.Errorf("/ does not say what to do next: %q", rec.Body)
	}
}

// The company realm has its own queue: its worker and its accounts reach it,
// nobody without the right to the invoice overview does.
func TestWorkListenerQueue(t *testing.T) {
	d := newHub().deps
	d.WorkInvoices = fakeInvoices{}
	h := NewWork(d)
	if rec := do(h, "POST", "/v1/work/claim", "node-token", `{"version":"1","engine":"local"}`); rec.Code != 200 {
		t.Errorf("claim: %d %s", rec.Code, rec.Body)
	}
	body := `{"type":"work.invoice_summary","space":"work","instruction":"2026-12-31","idempotency_key":"k"}`
	for token, status := range map[string]int{"adam": 403, "narrow": 403, "child": 403} {
		for _, req := range [][3]string{{"POST", "/v1/tasks", body}, {"GET", "/v1/tasks", ""}, {"GET", "/v1/tasks/t1", ""}} {
			if rec := do(h, req[0], req[1], token, req[2]); rec.Code != status {
				t.Errorf("%s %s %s: %d, want %d", token, req[0], req[1], rec.Code, status)
			}
		}
	}
}

func TestMCPRefusesBrowserSession(t *testing.T) {
	d := newHub().deps
	for name, h := range map[string]http.Handler{"private": NewPrivate(d), "public": NewPublic(d), "work": NewWork(d)} {
		rec := do(h, "POST", "/mcp", "session", "{}")
		if rec.Code != 401 || !strings.Contains(rec.Header().Get("WWW-Authenticate"), `error="invalid_token"`) {
			t.Errorf("%s: session token on /mcp: %d %q", name, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
	}
	if rec := do(NewPrivate(d), "GET", "/v1/me", "session", ""); rec.Code != 200 {
		t.Errorf("session on REST: %d", rec.Code)
	}
}

func TestPrivateStaticAndRouteOnlyLog(t *testing.T) {
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(old)

	d := withStubs(newHub().deps)
	d.UIRoutes = stubRoutes("GET /invite/{token}", "GET /approve/{token}")
	private := NewPrivate(d)
	rec := do(private, "GET", "/static/style.css", "", "")
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/css") {
		t.Errorf("style.css: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Errorf("Referrer-Policy %q", got)
	}
	do(private, "GET", "/invite/SECRET-INVITE", "", "")
	do(private, "GET", "/approve/SECRET-APPROVAL", "", "")
	do(private, "GET", "/nowhere/SECRET-PATH", "", "")
	if strings.Contains(log.String(), "SECRET") {
		t.Errorf("log holds a real path:\n%s", log.String())
	}
	if !strings.Contains(log.String(), `"route":"GET /invite/{token}"`) {
		t.Errorf("log lacks the route pattern:\n%s", log.String())
	}
}
