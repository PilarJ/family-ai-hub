package web

// Linking an account by OAuth, through the pages and the real middleware,
// against a synthetic authorization server.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/httpapi"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// signInShop is the test shop behind its own authorization server.
type signInShop struct {
	url     string
	mu      sync.Mutex
	codes   map[string]bool // issued and not used
	tokens  map[string]bool
	secrets []string // every code, token and PKCE verifier there was
	refuse  bool     // answer the exchange with an error that repeats the request
	n       int
}

func newSignInShop(t *testing.T, shop *mcp.Server) *signInShop {
	t.Helper()
	a := &signInShop{codes: map[string]bool{}, tokens: map[string]bool{}}
	tools := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return shop }, &mcp.StreamableHTTPOptions{Stateless: true})
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			a.mu.Lock()
			ok := a.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			a.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			tools.ServeHTTP(w, r)
			return
		}
		a.serve(w, r)
	}))
	t.Cleanup(front.Close)
	a.url = front.URL
	return a
}

func (a *signInShop) serve(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp":
		reply(200, map[string]any{"resource": a.url + "/mcp", "authorization_servers": []string{a.url}})
	case "/.well-known/oauth-authorization-server":
		reply(200, map[string]any{"issuer": a.url, "authorization_endpoint": a.url + "/authorize", "token_endpoint": a.url + "/token",
			"registration_endpoint": a.url + "/register", "code_challenge_methods_supported": []string{"S256"}})
	case "/register":
		reply(201, map[string]any{"client_id": "registered", "token_endpoint_auth_method": "none"})
	case "/token":
		_ = r.ParseForm()
		code := r.PostForm.Get("code")
		a.secrets = append(a.secrets, r.PostForm.Get("code_verifier"))
		if a.refuse || !a.codes[code] {
			reply(400, map[string]any{"error": "invalid_grant", "error_description": "bad " + r.PostForm.Encode()})
			return
		}
		delete(a.codes, code)
		a.n++
		access, refresh := fmt.Sprintf("secret-access-%d", a.n), fmt.Sprintf("secret-refresh-%d", a.n)
		a.tokens[access] = true
		a.secrets = append(a.secrets, access, refresh)
		reply(200, map[string]any{"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": 3600})
	default:
		http.NotFound(w, r)
	}
}

// consent is the member agreeing: the query of the way back to the Hub.
func (a *signInShop) consent(t *testing.T, authorizationURL string) url.Values {
	t.Helper()
	u, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != a.url+"/authorize" || q.Get("redirect_uri") != "http://hub.test/connections/mcp/callback" ||
		q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("state") == "" {
		t.Fatal(authorizationURL)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	code := fmt.Sprintf("secret-code-%d", a.n)
	a.codes[code] = true
	a.secrets = append(a.secrets, code)
	return url.Values{"state": {q.Get("state")}, "code": {code}}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestMCPLinkRoundTrip(t *testing.T) {
	logs := &lockedBuffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })

	h := newMCPHub(t)
	a := newSignInShop(t, h.shop)
	// The request log and headers of a running Hub.
	h.app.h = httpapi.NewPrivate(httpapi.Deps{BaseURL: "http://hub.test", UIRoutes: New(h.cfg).Routes})
	// A second browser of the owner.
	other := *h.ids["adam"]
	if err := h.pool.QueryRow(context.Background(), `INSERT INTO connections(principal_id,kind,client_name,audience)
		VALUES($1,'session','test','private') RETURNING id::text`, other.Principal.ID).Scan(&other.ConnectionID); err != nil {
		t.Fatal(err)
	}
	h.ids["adam2"] = &other

	const hub = "http://hub.test"
	var answers []string
	record := func(w *httptest.ResponseRecorder) *httptest.ResponseRecorder {
		answers = append(answers, fmt.Sprint(w.Header(), w.Body.String()))
		return w
	}
	path, _, _ := strings.Cut(h.to(h.sure("adam", hub+"/settings/mcp/add", "name", "Obchod", "slug", "shop",
		"url", a.url+"/mcp", "allow_private", "1", "auth", "oauth", "account_mode", "member")), "?")
	id := path[strings.LastIndex(path, "/")+1:]
	link := hub + "/connections/mcp/accounts/" + id + "/link"
	start := func() url.Values {
		t.Helper()
		return a.consent(t, h.to(record(h.sure("adam", link))))
	}
	back := func(user string, q url.Values, status int) string {
		t.Helper()
		return h.status(record(h.get(user, hub+"/connections/mcp/callback?"+q.Encode())), status)
	}
	linked := func() int { return h.count(`SELECT count(*) FROM mcp_accounts`) }

	// Starting asks for the password.
	has(t, h.status(h.post("adam", link), http.StatusOK), `type="password"`)

	q := start()
	wrong := url.Values{"state": {"made-up"}, "code": q["code"]}
	has(t, back("adam", wrong, http.StatusNotFound), "Začněte znovu")
	has(t, back("adam", url.Values{"code": q["code"]}, http.StatusNotFound), "Začněte znovu")
	// Another member and another browser cannot finish it, nor spoil it.
	back("eva", q, http.StatusNotFound)
	back("adam2", q, http.StatusNotFound)
	if back("", q, http.StatusSeeOther); linked() != 0 {
		t.Fatal("linked by somebody else")
	}
	if to := h.to(record(h.get("adam", hub+"/connections/mcp/callback?"+q.Encode()))); to != "/connections/mcp?msg=mcp_linked" {
		t.Fatal(to)
	}
	has(t, h.page("adam", hub+"/connections/mcp?msg=mcp_linked"), "připojeno")
	has(t, back("adam", q, http.StatusNotFound), "Začněte znovu") // used
	if linked() != 1 {
		t.Fatal("accounts:", linked())
	}
	// The stored token works.
	h.to(h.post("adam", hub+path+"/test"))
	has(t, h.page("adam", hub+path), "cart")

	h.exec(`DELETE FROM mcp_accounts`)
	// The state of an older flow of another member is foreign to the owner too.
	q = start()
	h.exec(`UPDATE mcp_oauth_states SET principal_id=$1, connection_id=$2`, h.ids["eva"].Principal.ID, h.ids["eva"].ConnectionID)
	back("adam", q, http.StatusNotFound)

	q = start()
	q.Set("iss", "https://evil.example")
	has(t, back("adam", q, http.StatusBadGateway), "jiného přihlašovacího serveru")

	q = start()
	denied := url.Values{"state": q["state"], "error": {"access_denied"}, "error_description": {"<script>x</script>"}}
	lacks(t, back("adam", denied, http.StatusBadRequest), "<script>x")
	back("adam", q, http.StatusNotFound) // the refusal used the state up

	q = start()
	h.exec(`UPDATE mcp_oauth_states SET expires_at=now()-interval '1 second'`)
	has(t, back("adam", q, http.StatusNotFound), "Začněte znovu")

	a.mu.Lock()
	a.refuse = true
	a.mu.Unlock()
	has(t, back("adam", start(), http.StatusBadRequest), "Připojení účtu se nepovedlo, zkuste to znovu")
	if linked() != 0 {
		t.Fatal("linked by a failed sign-in")
	}

	// No code, token or verifier left the exchange.
	var audit string
	if err := h.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(a::text, chr(10)),'') FROM audit a`).Scan(&audit); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "/connections/mcp/callback") || audit == "" {
		t.Fatal("nothing was recorded to check")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, secret := range a.secrets {
		if secret == "" {
			continue
		}
		for name, text := range map[string]string{"answers": strings.Join(answers, "\n"), "logs": logs.String(), "audit": audit} {
			if strings.Contains(text, secret) {
				t.Errorf("%s carry %q", name, secret)
			}
		}
	}
}
