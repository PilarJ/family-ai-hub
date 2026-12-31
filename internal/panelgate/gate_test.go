package panelgate

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

const id = "0b6f3c3e-8a1d-4f57-9c2e-5a1b2c3d4e5f"

// hub records what reaches it.
type hub struct {
	*httptest.Server
	got    []*http.Request
	bodies []string
	answer http.HandlerFunc
}

func newHub(t *testing.T) *hub {
	h := &hub{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.got, h.bodies = append(h.got, r), append(h.bodies, string(body))
		if h.answer != nil {
			h.answer(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	t.Cleanup(h.Close)
	return h
}

func newGate(t *testing.T, upstream string) http.Handler {
	t.Helper()
	g, err := New(upstream)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func ask(h http.Handler, method, target string, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, body)
	r.Header.Set("Authorization", "Bearer secret-token")
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestOnlyTheListedPathsReachTheHub(t *testing.T) {
	h := newHub(t)
	g := newGate(t, h.URL)
	allowed := [][2]string{
		{"GET", "/v1/me"}, {"GET", "/v1/panel/summary"}, {"GET", "/v1/events?from=2027-01-01&days=3"},
		{"GET", "/v1/energy/recommendation?appliances=mycka"}, {"POST", "/v1/todos"},
		{"POST", "/v1/todos/" + id + "/complete"}, {"POST", "/v1/list-items"}, {"POST", "/v1/list-items/check"},
		{"POST", "/v1/list-items/uncheck"}, {"POST", "/v1/notices/act"},
	}
	for _, c := range allowed {
		before := len(h.got)
		if w := ask(g, c[0], c[1], nil); w.Code != http.StatusOK || len(h.got) != before+1 {
			t.Errorf("%s %s: %d, reached %v", c[0], c[1], w.Code, len(h.got) > before)
		} else if got := h.got[before].URL.RequestURI(); got != c[1] {
			t.Errorf("%s %s arrived as %s", c[0], c[1], got)
		}
	}
	before := len(h.got)
	for _, c := range [][2]string{
		{"GET", "/"}, {"GET", "/login"}, {"POST", "/login"}, {"GET", "/mcp"}, {"POST", "/mcp"}, {"GET", "/metrics"},
		{"GET", "/healthz"}, {"GET", "/readyz"}, {"GET", "/static/style.css"}, {"GET", "/oauth/authorize"},
		{"GET", "/.well-known/oauth-protected-resource/mcp"}, {"GET", "/v1/export"}, {"GET", "/v1/files/" + id},
		{"GET", "/v1/records/" + id + "/files"}, {"POST", "/v1/work/claim"}, {"GET", "/v1/tasks"},
		{"POST", "/v1/me"}, {"GET", "/v1/todos"}, {"GET", "/v1/notices/act"}, {"PUT", "/v1/todos"},
		{"DELETE", "/v1/me"}, {"HEAD", "/v1/me"}, {"OPTIONS", "/v1/me"}, {"PATCH", "/v1/list-items"},
		{"POST", "/v1/todos/" + id}, {"POST", "/v1/todos/" + id + "/reopen"}, {"POST", "/v1/todos/abc/complete"},
		{"POST", "/v1/todos//complete"}, {"POST", "/v1/todos/" + strings.ToUpper(id) + "/complete"},
		// Spellings the Hub and the gate could read differently.
		{"GET", "/v1/panel%2Fsummary"}, {"GET", "/v1/%6De"}, {"POST", "/v1/todos/" + id + "%2Fcomplete"},
		{"GET", "/v1/me/../export"}, {"GET", "/v1/panel/summary/.."}, {"GET", "/v1/./me"}, {"GET", "//v1/me"},
		{"GET", "/v1//me"}, {"GET", "/V1/me"}, {"GET", "/v1/ME"}, {"GET", "/v1/me/"}, {"GET", "/v1/events/"},
		// A query only where the integration sends one.
		{"GET", "/v1/me?x=1"}, {"POST", "/v1/todos?x=1"}, {"GET", "/v1/me?"},
	} {
		if w := ask(g, c[0], c[1], nil); w.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d", c[0], c[1], w.Code)
		}
	}
	if len(h.got) != before {
		t.Fatalf("%d refused requests reached the Hub", len(h.got)-before)
	}
}

func TestOnlyThreeHeadersAndTheMarkArePassed(t *testing.T) {
	h := newHub(t)
	ask(newGate(t, h.URL), "POST", "/v1/todos", strings.NewReader(`{"title":"x"}`),
		"Content-Type", "application/json", "Accept", "application/json", "Cookie", "session=1", "Origin", "http://evil",
		"X-Forwarded-For", "10.0.0.1", "X-Familyhub-Gate", "forged", "User-Agent", "x", "Connection", "Authorization")
	r := h.got[0]
	var names []string
	for name := range r.Header {
		names = append(names, name)
	}
	slices.Sort(names)
	want := []string{"Accept", "Authorization", "Content-Length", "Content-Type", http.CanonicalHeaderKey(domain.PanelGateHeader)}
	slices.Sort(want)
	if !slices.Equal(names, want) || r.Header.Get(domain.PanelGateHeader) != domain.PanelGateValue ||
		r.Header.Get("Authorization") != "Bearer secret-token" || h.bodies[0] != `{"title":"x"}` {
		t.Fatalf("headers %v, mark %q, body %q", names, r.Header.Get(domain.PanelGateHeader), h.bodies[0])
	}
}

func TestOnlyStatusTypeAndBodyComeBack(t *testing.T) {
	h := newHub(t)
	h.answer = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "session=1")
		w.Header().Set("X-Other", "1")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":{}}`)
	}
	w := ask(newGate(t, h.URL), "GET", "/v1/me", nil)
	if w.Code != http.StatusConflict || w.Body.String() != `{"error":{}}` || w.Header().Get("Content-Type") != "application/json" ||
		w.Header().Get("Set-Cookie") != "" || w.Header().Get("X-Other") != "" {
		t.Fatalf("%d %v %q", w.Code, w.Header(), w.Body)
	}
	// A redirect is neither followed nor passed on.
	h.answer = func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/login", http.StatusSeeOther) }
	before := len(h.got)
	w = ask(newGate(t, h.URL), "GET", "/v1/me", nil)
	if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || len(h.got) != before+1 {
		t.Fatalf("redirect: %d %v", w.Code, w.Header())
	}
}

func TestNothingIsPassedWithoutABearerOrWithALargeBody(t *testing.T) {
	h := newHub(t)
	g := newGate(t, h.URL)
	for _, auth := range []string{"", "Basic abc", "Bearer ", "Bearer"} {
		if w := ask(g, "GET", "/v1/me", nil, "Authorization", auth); w.Code != http.StatusUnauthorized {
			t.Errorf("Authorization %q: %d", auth, w.Code)
		}
	}
	if w := ask(g, "POST", "/v1/todos", bytes.NewReader(make([]byte, maxBody+1))); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large body: %d", w.Code)
	}
	// Without a declared length too.
	if w := ask(g, "POST", "/v1/todos", io.MultiReader(bytes.NewReader(make([]byte, maxBody+1)))); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("large chunked body: %d", w.Code)
	}
	if w := ask(g, "POST", "/v1/todos", &broken{}); w.Code != http.StatusBadRequest {
		t.Errorf("unreadable body: %d", w.Code)
	}
	if len(h.got) != 0 {
		t.Fatalf("%d requests reached the Hub", len(h.got))
	}
	if w := ask(g, "POST", "/v1/todos", bytes.NewReader(make([]byte, maxBody))); w.Code != http.StatusOK {
		t.Errorf("body of the limit: %d", w.Code)
	}
}

type broken struct{}

func (*broken) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestLogHoldsNoTokenQueryBodyOrPath(t *testing.T) {
	var out bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&out, nil)))
	defer slog.SetDefault(old)
	h := newHub(t)
	g := newGate(t, h.URL)
	ask(g, "GET", "/v1/energy/recommendation?appliances=tajne", nil)
	ask(g, "POST", "/v1/todos", strings.NewReader("tajne"))
	ask(g, "GET", "/tajne/secret-token", nil)
	ask(g, "POST", "/v1/todos/"+id+"/complete", nil)
	h.Close()
	if w := ask(g, "GET", "/v1/events?from=tajne", nil); w.Code != http.StatusBadGateway {
		t.Fatalf("a Hub that does not answer: %d", w.Code)
	}
	for _, secret := range []string{"secret-token", "tajne", id} {
		if strings.Contains(out.String(), secret) {
			t.Errorf("the log holds %q:\n%s", secret, out.String())
		}
	}
	if !strings.Contains(out.String(), "/v1/todos/{id}/complete") {
		t.Errorf("no route in the log:\n%s", out.String())
	}
}

// The list is what the integration calls, no more and no less.
func TestListMatchesTheIntegration(t *testing.T) {
	dir := "../../deploy/ha-integration/custom_components/family_hub"
	files, err := filepath.Glob(filepath.Join(dir, "*.py"))
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	call := regexp.MustCompile(`(?:\.request\("(GET|POST)",\s*|\.(write)\()f?"([^"?]+)`)
	param := regexp.MustCompile(`\{[a-z_]+\}`)
	var used []string
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range call.FindAllStringSubmatch(string(raw), -1) {
			method := m[1]
			if m[2] != "" {
				method = "POST"
			}
			used = append(used, method+" "+param.ReplaceAllString(m[3], "{id}"))
		}
	}
	var listed []string
	for _, r := range routes {
		listed = append(listed, r.method+" "+r.path)
	}
	slices.Sort(used)
	slices.Sort(listed)
	if used = slices.Compact(used); !slices.Equal(used, listed) {
		t.Fatalf("integration calls\n%q\nthe gate lets through\n%q", used, listed)
	}
}
