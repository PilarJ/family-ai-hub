package connect

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// authShop is a shop behind its own authorization server, with rotating
// refresh tokens.
type authShop struct {
	*shop
	front *httptest.Server

	mu         sync.Mutex
	n          int
	access     map[string]string // access token -> user
	refresh    map[string]string // refresh token -> user
	codes      map[string]string
	refreshes  int
	registers  int
	revoked    []string
	clientSeen string
	cimd       bool
	ttl        int    // lifetime of access tokens; 0 = an hour
	moved      string // path of another authorization server the resource names
	stray      int    // requests sent to that one
}

func newAuthShop(t *testing.T) *authShop {
	t.Helper()
	a := &authShop{shop: newShop(t), access: map[string]string{}, refresh: map[string]string{}, codes: map[string]string{}}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return a.mcp }, &mcp.StreamableHTTPOptions{Stateless: true})
	a.front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			a.mu.Lock()
			_, ok := a.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			a.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			handler.ServeHTTP(w, r)
			return
		}
		a.serve(w, r)
	}))
	t.Cleanup(a.front.Close)
	return a
}

func (a *authShop) serve(w http.ResponseWriter, r *http.Request) {
	base := a.front.URL
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch r.URL.Path {
	case "/.well-known/oauth-protected-resource/mcp":
		reply(200, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base + a.moved}})
	case "/.well-known/oauth-authorization-server":
		reply(200, map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token",
			"registration_endpoint": base + "/register", "revocation_endpoint": base + "/revoke",
			"code_challenge_methods_supported": []string{"S256"}, "client_id_metadata_document_supported": a.cimd})
	case "/.well-known/oauth-authorization-server/other":
		reply(200, map[string]any{"issuer": base + "/other", "authorization_endpoint": base + "/other/authorize",
			"token_endpoint": base + "/other/token", "registration_endpoint": base + "/other/register",
			"code_challenge_methods_supported": []string{"S256"}})
	case "/other/register", "/other/token":
		a.stray++
		reply(201, map[string]any{"client_id": "stray", "token_endpoint_auth_method": "none"})
	case "/register":
		a.registers++
		reply(201, map[string]any{"client_id": "registered", "token_endpoint_auth_method": "none"})
	case "/token":
		_ = r.ParseForm()
		a.clientSeen = r.PostForm.Get("client_id")
		if user, _, ok := r.BasicAuth(); ok {
			a.clientSeen = user
		}
		var user string
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			user = a.codes[r.PostForm.Get("code")]
			delete(a.codes, r.PostForm.Get("code"))
		case "refresh_token":
			a.refreshes++
			user = a.refresh[r.PostForm.Get("refresh_token")]
			delete(a.refresh, r.PostForm.Get("refresh_token")) // rotation
		}
		if user == "" {
			reply(400, map[string]any{"error": "invalid_grant"})
			return
		}
		a.n++
		at, rt := fmt.Sprintf("access-%s-%d", user, a.n), fmt.Sprintf("refresh-%s-%d", user, a.n)
		a.access[at], a.refresh[rt] = user, user
		reply(200, map[string]any{"access_token": at, "refresh_token": rt, "token_type": "Bearer", "expires_in": cmp.Or(a.ttl, 3600)})
	case "/revoke":
		_ = r.ParseForm()
		a.revoked = append(a.revoked, r.PostForm.Get("token"))
		_, _ = io.WriteString(w, "{}")
	default:
		http.NotFound(w, r)
	}
}

// consent is what the member's browser and the authorization server do.
func (a *authShop) consent(t *testing.T, authorizationURL, user string) Callback {
	t.Helper()
	u, err := url.Parse(authorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("redirect_uri") != baseURL+CallbackPath || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") == "" || q.Get("resource") != a.front.URL+"/mcp" {
		t.Fatal(authorizationURL)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.codes["code-"+user] = user
	return Callback{State: q.Get("state"), Code: "code-" + user}
}

func (w *world) link(a *authShop, id *domain.Identity, server, user string) {
	w.t.Helper()
	to, err := w.s.StartLink(ctx, id, server)
	w.must(err)
	_, err = w.s.FinishLink(ctx, id, a.consent(w.t, to, user))
	w.must(err)
}

func TestLinkStateIsBoundAndSingleUse(t *testing.T) {
	w := newWorld(t)
	a := newAuthShop(t)
	server := w.server("shop", a.front.URL+"/mcp", "oauth", "member")
	adam := w.web("adam")
	_, err := w.s.StartLink(ctx, w.ai("adam"), server)
	wantCode(t, err, "forbidden")
	_, err = w.s.StartLink(ctx, w.web("eva"), server) // no tool granted yet
	wantCode(t, err, "not_found")

	to, err := w.s.StartLink(ctx, adam, server)
	w.must(err)
	back := a.consent(t, to, "adam")
	// Another member or another sign-in cannot finish it.
	_, err = w.s.FinishLink(ctx, w.web("eva"), back)
	wantCode(t, err, "not_found")
	_, err = w.s.FinishLink(ctx, w.web("adam"), back)
	wantCode(t, err, "not_found")
	_, err = w.s.FinishLink(ctx, adam, back)
	w.must(err)
	_, err = w.s.FinishLink(ctx, adam, back)
	wantCode(t, err, "not_found")
	if a.registers != 1 || a.clientSeen != "registered" {
		t.Fatal(a.registers, a.clientSeen)
	}
	// Expired, wrong issuer and refused.
	to, err = w.s.StartLink(ctx, adam, server)
	w.must(err)
	back = a.consent(t, to, "adam")
	_, err = w.pool.Exec(ctx, `UPDATE mcp_oauth_states SET expires_at=now()-interval '1 second'`)
	w.must(err)
	_, err = w.s.FinishLink(ctx, adam, back)
	wantCode(t, err, "not_found")
	to, err = w.s.StartLink(ctx, adam, server)
	w.must(err)
	back = a.consent(t, to, "adam")
	back.Iss = "https://evil.example"
	_, err = w.s.FinishLink(ctx, adam, back)
	wantCode(t, err, "iss_mismatch")
	to, err = w.s.StartLink(ctx, adam, server)
	w.must(err)
	back = a.consent(t, to, "adam")
	_, err = w.s.FinishLink(ctx, adam, Callback{State: back.State, Error: "access_denied"})
	wantCode(t, err, "link_refused")
	if a.registers != 1 {
		t.Fatal("registered again:", a.registers)
	}
}

func TestRefreshOnceAndRevokeOnDisconnect(t *testing.T) {
	w := newWorld(t)
	a := newAuthShop(t)
	server := w.server("shop", a.front.URL+"/mcp", "oauth", "member")
	adam := w.web("adam")
	w.link(a, adam, server, "adam")
	ids := w.approve(server, map[string]string{"cart": "read"})
	w.grant(ids["cart"], "adam")
	w.grant(ids["cart"], "eva")
	w.link(a, w.web("eva"), server, "eva")

	expire := func() {
		_, err := w.pool.Exec(ctx, `UPDATE mcp_accounts SET expires_at=now()`)
		w.must(err)
	}
	expire()
	ai := w.ai("adam")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := w.call(ai, "shop__cart", `{}`)
			if err != nil || !strings.Contains(text(got), "data of") {
				t.Error(err, text(got))
			}
		}()
	}
	wg.Wait()
	if a.refreshes != 1 {
		t.Fatal("refreshes:", a.refreshes)
	}
	// The rotated token is kept: the next refresh works too.
	expire()
	_, err := w.call(ai, "shop__cart", `{}`)
	w.must(err)

	// A crash after the server rotated and before the Hub saved: the link is
	// marked for a new sign-in and the dead token is not used again.
	expire()
	a.mu.Lock()
	for token, user := range a.refresh {
		if user == "adam" {
			delete(a.refresh, token)
		}
	}
	a.mu.Unlock()
	_, err = w.pool.Exec(ctx, `UPDATE mcp_accounts SET refresh_lease=gen_random_uuid(), refresh_until=now()-interval '1 second'`)
	w.must(err)
	_, err = w.call(ai, "shop__cart", `{}`)
	wantCode(t, err, "needs_reconnect")
	before := a.refreshes
	_, err = w.call(ai, "shop__cart", `{}`)
	wantCode(t, err, "needs_reconnect")
	if a.refreshes != before {
		t.Fatal("dead token used again")
	}
	accounts, err := w.s.MyAccounts(ctx, adam)
	w.must(err)
	if len(accounts) != 1 || accounts[0].Status != "needs_reconnect" {
		t.Fatalf("%+v", accounts)
	}
	// Eva is not affected, and disconnecting revokes her tokens at the source.
	_, err = w.call(w.ai("eva"), "shop__cart", `{}`)
	w.must(err)
	w.must(w.s.Disconnect(ctx, w.web("eva"), server))
	w.must(w.s.Sweep(ctx))
	joined := strings.Join(a.revoked, " ")
	if !strings.Contains(joined, "refresh-eva") || strings.Contains(joined, "adam") {
		t.Fatal(a.revoked)
	}
	var queued int
	w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_revocations`).Scan(&queued))
	if queued != 0 {
		t.Fatal("still queued", queued)
	}
	// Removing the server revokes the rest.
	w.must(w.s.RemoveServer(ctx, adam, server))
	w.must(w.s.Sweep(ctx))
	if !strings.Contains(strings.Join(a.revoked, " "), "refresh-adam") {
		t.Fatal(a.revoked)
	}
}

// The registration order: the owner's client, then the client ID metadata
// document, then dynamic registration.
func TestRegistrationOrder(t *testing.T) {
	w := newWorld(t)
	a := newAuthShop(t)
	a.cimd = true
	s, err := New(Config{Pool: w.pool, SecretKey: secretKey, Gateway: w.gw, BaseURL: baseURL, PublicURL: func() string { return "https://hub.example/" }})
	w.must(err)
	w.s = s
	adam := w.web("adam")
	start := func(server string) string {
		to, err := w.s.StartLink(ctx, adam, server)
		w.must(err)
		u, err := url.Parse(to)
		w.must(err)
		return u.Query().Get("client_id")
	}
	if got := start(w.server("meta", a.front.URL+"/mcp", "oauth", "member")); got != "https://hub.example"+ClientMetadataPath {
		t.Fatal(got)
	}
	id, err := w.s.AddServer(ctx, adam, ServerInput{Slug: "own", Name: "own", Kind: "remote", URL: a.front.URL + "/mcp",
		AllowPrivate: true, Auth: "oauth", AccountMode: "member", ClientID: "mine", ClientSecret: "very-secret"})
	w.must(err)
	if got := start(id); got != "mine" || a.registers != 0 {
		t.Fatal(got, a.registers)
	}

	// The document the public listener serves.
	rec := httptest.NewRecorder()
	w.s.ClientMetadata(rec, httptest.NewRequest(http.MethodGet, ClientMetadataPath, nil))
	var doc map[string]any
	w.must(json.Unmarshal(rec.Body.Bytes(), &doc))
	if rec.Code != 200 || doc["client_id"] != "https://hub.example"+ClientMetadataPath ||
		fmt.Sprint(doc["redirect_uris"]) != "["+baseURL+CallbackPath+"]" || doc["token_endpoint_auth_method"] != "none" {
		t.Fatal(rec.Code, rec.Body.String())
	}
}

// A server issuing very short tokens must not make the Hub renew in a circle,
// and a refused token makes only that account renew.
func TestShortLivedAndRefusedTokens(t *testing.T) {
	w := newWorld(t)
	a := newAuthShop(t)
	server := w.server("shop", a.front.URL+"/mcp", "oauth", "member")
	adam := w.web("adam")
	w.link(a, adam, server, "adam")
	ids := w.approve(server, map[string]string{"cart": "read"})
	w.grant(ids["cart"], "adam")
	w.grant(ids["cart"], "eva")
	w.link(a, w.web("eva"), server, "eva")

	a.mu.Lock()
	a.ttl = 30
	a.mu.Unlock()
	_, err := w.pool.Exec(ctx, `UPDATE mcp_accounts SET expires_at=now()`)
	w.must(err)
	_, err = w.call(w.ai("adam"), "shop__cart", `{}`)
	w.must(err)
	if a.refreshes != 1 {
		t.Fatal("refreshes:", a.refreshes)
	}

	_, err = w.pool.Exec(ctx, `UPDATE mcp_accounts SET expires_at=now()+interval '1 hour'`)
	w.must(err)
	a.mu.Lock()
	a.access = map[string]string{}
	a.mu.Unlock()
	_, err = w.call(w.ai("adam"), "shop__cart", `{}`)
	wantCode(t, err, "auth_required")
	var expired int
	w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_accounts WHERE expires_at<=now()`).Scan(&expired))
	if expired != 1 {
		t.Fatal("accounts marked:", expired)
	}
}

func TestGatewayErrorText(t *testing.T) {
	for message, want := range map[string]string{"čas vypršel": "Čas vypršel.", "": "Server neodpověděl správně."} {
		got := gatewayError(&gwapi.Error{Code: "upstream_error", Message: message}).Error()
		if !strings.Contains(got, want) {
			t.Errorf("%q: %q", message, got)
		}
	}
}
