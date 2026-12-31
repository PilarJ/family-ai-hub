package oauth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/identity"

	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const (
	password = "velmi-dlouhe-heslo-1"
	callback = "http://127.0.0.1:7777/callback"
	verifier = "0123456789012345678901234567890123456789abcd"
)

var ctx = context.Background()

func challenge(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type env struct {
	pool *pgxpool.Pool
	ids  *identity.Service
	s    *Server
	url  string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool := dbtest.New(t)
	ids := identity.New(pool)
	for _, name := range []string{"adam", "eva"} {
		in := domain.NewPrincipal{Name: name, DisplayName: name, Profile: domain.ProfileAdult, IsOwner: name == "adam"}
		if _, err := ids.CreatePrincipal(ctx, nil, in); err != nil {
			t.Fatal(err)
		}
		invite, _, err := ids.CreateInvite(ctx, nil, name, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := ids.AcceptInvite(ctx, invite, password, domain.AudiencePrivate); err != nil {
			t.Fatal(err)
		}
	}
	return serve(t, pool, ids, domain.AudiencePrivate, nil)
}

// serve starts one listener: the authorization server plus a small protected
// MCP endpoint standing in for the real one.
func serve(t *testing.T, pool *pgxpool.Pool, ids *identity.Service, aud domain.Audience, oidcCfg *OIDCConfig) *env {
	t.Helper()
	mux := http.NewServeMux()
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	s, err := New(Config{Pool: pool, Identity: ids, Audience: aud, BaseURL: ts.URL, OIDC: oidcCfg})
	if err != nil {
		t.Fatal(err)
	}
	s.Routes(mux)

	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "whoami"}, func(c context.Context, req *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
		id, err := ids.Authenticate(c, strings.TrimPrefix(req.Extra.Header.Get("Authorization"), "Bearer "), aud)
		if err != nil {
			return nil, nil, err
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: id.Principal.Name}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if _, err := ids.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), aud); err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.ResourceMetadataURL()+`"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	return &env{pool, ids, s, ts.URL}
}

type browser struct {
	t *testing.T
	c *http.Client
	e *env
}

func (e *env) browser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t, &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, e}
}

type page struct {
	status   int
	location string
	body     string
	header   http.Header
}

func (b *browser) do(req *http.Request) page {
	res, err := b.c.Do(req)
	if err != nil {
		b.t.Error(err)
		return page{header: http.Header{}}
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return page{res.StatusCode, res.Header.Get("Location"), string(body), res.Header}
}

func (b *browser) abs(path string) string {
	if strings.HasPrefix(path, "/") {
		return b.e.url + path
	}
	return path
}

func (b *browser) get(path string) page {
	req, _ := http.NewRequest("GET", b.abs(path), nil)
	return b.do(req)
}

func (b *browser) post(path string, form url.Values, header ...string) page {
	req, _ := http.NewRequest("POST", b.abs(path), strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	return b.do(req)
}

var hiddenField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

func hidden(body string) url.Values {
	out := url.Values{}
	for _, m := range hiddenField.FindAllStringSubmatch(body, -1) {
		out.Set(m[1], strings.ReplaceAll(strings.ReplaceAll(m[2], "&#43;", "+"), "&amp;", "&"))
	}
	return out
}

// consentForm follows an authorization URL through the login to the consent page.
func (b *browser) consentForm(authorize, name string) page {
	b.t.Helper()
	p := b.get(authorize)
	if p.status == http.StatusSeeOther && strings.HasPrefix(p.location, "/oauth/login?") {
		u, _ := url.Parse(p.location)
		p = b.post("/oauth/login", url.Values{"name": {name}, "password": {password}, "return_to": {u.Query().Get("return_to")}})
		if p.status != http.StatusSeeOther {
			b.t.Fatalf("login: %d %s", p.status, p.body)
		}
		p = b.get(p.location)
	}
	return p
}

// approve returns the query of the redirect back to the client.
func (b *browser) approve(authorize, name string) url.Values {
	b.t.Helper()
	p := b.consentForm(authorize, name)
	if p.status != http.StatusOK {
		b.t.Fatalf("consent: %d %s %s", p.status, p.location, p.body)
	}
	form := hidden(p.body)
	form.Set("decision", "allow")
	form.Set("password", password)
	p = b.post("/oauth/authorize", form)
	if p.status != http.StatusSeeOther {
		b.t.Fatalf("decision: %d %s", p.status, p.body)
	}
	u, _ := url.Parse(p.location)
	return u.Query()
}

func (b *browser) api(path string, form url.Values, header ...string) (int, map[string]any) {
	b.t.Helper()
	p := b.post(path, form, header...)
	var out map[string]any
	if p.body != "" {
		if err := json.Unmarshal([]byte(p.body), &out); err != nil {
			b.t.Errorf("%s: %d %s", path, p.status, p.body)
		}
	}
	return p.status, out
}

func (e *env) register(t *testing.T, redirect string) string {
	t.Helper()
	res, err := http.Post(e.url+"/oauth/register", "application/json",
		strings.NewReader(`{"client_name":"Test","redirect_uris":["`+redirect+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		ClientID string `json:"client_id"`
	}
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != http.StatusCreated {
		t.Fatal("register", res.StatusCode)
	}
	return out.ClientID
}

func (e *env) authorizeURL(clientID, redirect string, extra ...string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect}, "state": {"st+1"},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"}, "resource": {e.url + "/mcp"}}
	for i := 0; i+1 < len(extra); i += 2 {
		if extra[i+1] == "" {
			q.Del(extra[i])
		} else {
			q.Set(extra[i], extra[i+1])
		}
	}
	return "/oauth/authorize?" + q.Encode()
}

func codeForm(clientID, redirect, code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "client_id": {clientID}, "code": {code},
		"redirect_uri": {redirect}, "code_verifier": {verifier}}
}

func refreshForm(clientID, token string) url.Values {
	return url.Values{"grant_type": {"refresh_token"}, "client_id": {clientID}, "refresh_token": {token}}
}

// connect runs the whole flow and returns the client id and tokens.
func (e *env) connect(t *testing.T, name string) (string, string, string) {
	t.Helper()
	id := e.register(t, callback)
	b := e.browser(t)
	q := b.approve(e.authorizeURL(id, callback), name)
	status, tok := b.api("/oauth/token", codeForm(id, callback, q.Get("code")))
	if status != 200 || tok["expires_in"] != float64(3600) || tok["refresh_token"] == nil {
		t.Fatal(status, tok)
	}
	return id, tok["access_token"].(string), tok["refresh_token"].(string)
}

func (e *env) mcpStatus(t *testing.T, token string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", e.url+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// The official MCP client SDK discovers, registers, authorizes and calls a tool.
func TestSDKClientFullFlow(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	handler, err := auth.NewAuthorizationCodeHandler(&auth.AuthorizationCodeHandlerConfig{
		DynamicClientRegistrationConfig: &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "SDK", RedirectURIs: []string{callback}, GrantTypes: []string{"authorization_code", "refresh_token"},
			TokenEndpointAuthMethod: "none",
		}},
		AuthorizationCodeFetcher: func(_ context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			q := b.approve(args.URL, "eva")
			return &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: e.url + "/mcp", OAuthHandler: handler, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "whoami"})
	if err != nil || res.Content[0].(*mcp.TextContent).Text != "eva" {
		t.Fatal(res, err)
	}
}

func TestStaticClientWithoutResource(t *testing.T) {
	e := newEnv(t)
	const haRedirect = "https://my.home-assistant.io/redirect/oauth"
	id, secret, err := CreateClient(ctx, e.pool, "Home Assistant", []string{haRedirect})
	if err != nil {
		t.Fatal(err)
	}
	b := e.browser(t)
	q := b.approve(e.authorizeURL(id, haRedirect, "resource", "", "access_type", "offline", "prompt", "consent"), "eva")
	if q.Get("state") != "st+1" || q.Get("iss") != e.url {
		t.Fatal(q)
	}
	form := codeForm(id, haRedirect, q.Get("code"))
	// A wrong secret is refused without spending the code.
	form.Set("client_secret", "nope")
	if status, out := b.api("/oauth/token", form); status != 401 || out["error"] != "invalid_client" {
		t.Fatal(status, out)
	}
	form.Set("client_secret", secret)
	status, tok := b.api("/oauth/token", form)
	if status != 200 {
		t.Fatal(status, tok)
	}
	if e.mcpStatus(t, tok["access_token"].(string)) != 200 {
		t.Fatal("token not accepted")
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(id+":"+secret))
	status, tok2 := b.api("/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok["refresh_token"].(string)}}, "Authorization", basic)
	if status != 200 || tok2["refresh_token"] == tok["refresh_token"] {
		t.Fatal(status, tok2)
	}
	// Exact redirect URI only for pre-registered clients.
	p := b.get(e.authorizeURL(id, haRedirect+"/x"))
	if p.status != 400 || p.location != "" {
		t.Fatal(p.status, p.location)
	}
}

func TestCodeAndPKCE(t *testing.T) {
	e := newEnv(t)
	id := e.register(t, callback)
	b := e.browser(t)

	// Errors before a code is issued go back to the validated redirect URI.
	for _, extra := range [][]string{{"code_challenge_method", "plain"}, {"code_challenge", ""}, {"response_type", "token"}, {"resource", "https://other.example/mcp"}} {
		p := b.consentForm(e.authorizeURL(id, callback, extra...), "adam")
		u, _ := url.Parse(p.location)
		if p.status != 303 || !strings.HasPrefix(p.location, callback) || u.Query().Get("error") == "" || u.Query().Get("iss") != e.url {
			t.Fatal(extra, p.status, p.location)
		}
	}

	// A wrong verifier spends the code.
	q := b.approve(e.authorizeURL(id, callback), "adam")
	bad := codeForm(id, callback, q.Get("code"))
	bad.Set("code_verifier", strings.Repeat("x", 44))
	if status, out := b.api("/oauth/token", bad); status != 400 || out["error"] != "invalid_grant" {
		t.Fatal(status, out)
	}
	if status, _ := b.api("/oauth/token", codeForm(id, callback, q.Get("code"))); status != 400 {
		t.Fatal("code usable after failed PKCE")
	}

	// A wrong redirect URI or another client cannot redeem it.
	q = b.approve(e.authorizeURL(id, callback), "adam")
	other := e.register(t, callback)
	if status, _ := b.api("/oauth/token", codeForm(other, callback, q.Get("code"))); status != 400 {
		t.Fatal("other client redeemed the code")
	}

	// Reuse revokes what the first exchange created.
	status, tok := b.api("/oauth/token", codeForm(id, callback, q.Get("code")))
	if status != 200 || e.mcpStatus(t, tok["access_token"].(string)) != 200 {
		t.Fatal(status, tok)
	}
	if status, _ := b.api("/oauth/token", codeForm(id, callback, q.Get("code"))); status != 400 {
		t.Fatal("code reused")
	}
	if e.mcpStatus(t, tok["access_token"].(string)) != 401 {
		t.Fatal("connection survived code reuse")
	}

	// Expired code.
	q = b.approve(e.authorizeURL(id, callback), "adam")
	if _, err := e.pool.Exec(ctx, `UPDATE oauth_codes SET expires_at=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if status, _ := b.api("/oauth/token", codeForm(id, callback, q.Get("code"))); status != 400 {
		t.Fatal("expired code accepted")
	}

	// Loopback port is free to differ from the registration.
	b.approve(e.authorizeURL(id, "http://127.0.0.1:9/callback"), "adam")

	// Deny.
	p := b.consentForm(e.authorizeURL(id, callback), "adam")
	form := hidden(p.body)
	form.Set("decision", "deny")
	if p = b.post("/oauth/authorize", form); !strings.Contains(p.location, "error=access_denied") {
		t.Fatal(p.location)
	}
}

func (b *browser) refresh(id, token string) (int, string, string) {
	b.t.Helper()
	status, out := b.api("/oauth/token", refreshForm(id, token))
	access, _ := out["access_token"].(string)
	next, _ := out["refresh_token"].(string)
	return status, access, next
}

// One repeat within the grace period replaces the first answer, it never adds a
// second living branch.
func TestRefreshRepeatReplacesTheFirstChild(t *testing.T) {
	e := newEnv(t)
	id, access, refresh := e.connect(t, "eva")
	b := e.browser(t)
	_, access1, refresh1 := b.refresh(id, refresh)
	status, access2, refresh2 := b.refresh(id, refresh)
	if status != 200 || e.mcpStatus(t, access2) != 200 {
		t.Fatal("one repeat must be tolerated", status)
	}
	if e.mcpStatus(t, access1) != 401 {
		t.Fatal("replaced access token still works")
	}
	// The second repeat is reuse.
	if status, _, _ := b.refresh(id, refresh); status != 400 {
		t.Fatal("second repeat accepted")
	}
	for _, token := range []string{access, access2} {
		if e.mcpStatus(t, token) != 401 {
			t.Fatal("connection survived reuse")
		}
	}
	for _, token := range []string{refresh1, refresh2} {
		if status, _, _ := b.refresh(id, token); status != 400 {
			t.Fatal("refresh survived reuse")
		}
	}
}

func TestRefreshReuseIsDetected(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)

	// Whoever holds the replaced child gives away that two parties exist.
	id, _, refresh := e.connect(t, "eva")
	_, _, replaced := b.refresh(id, refresh)
	_, access2, _ := b.refresh(id, refresh)
	if status, _, _ := b.refresh(id, replaced); status != 400 || e.mcpStatus(t, access2) != 401 {
		t.Fatal("replaced child did not disconnect")
	}

	// Once the child was used, the parent cannot come back, grace or not.
	id, _, refresh = e.connect(t, "eva")
	_, _, child := b.refresh(id, refresh)
	_, access, _ := b.refresh(id, child)
	if status, _, _ := b.refresh(id, refresh); status != 400 || e.mcpStatus(t, access) != 401 {
		t.Fatal("parent accepted after its child was used")
	}

	// After the grace period even the first repeat is reuse.
	id, _, refresh = e.connect(t, "eva")
	_, access, _ = b.refresh(id, refresh)
	if _, err := e.pool.Exec(ctx, `UPDATE tokens SET used_at=now()-interval '31 seconds' WHERE used_at IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := b.refresh(id, refresh); status != 400 || e.mcpStatus(t, access) != 401 {
		t.Fatal("late repeat accepted")
	}
}

func TestRefreshParallel(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	for _, parallel := range []int{2, 8} {
		id, _, refresh := e.connect(t, "eva")
		var wg sync.WaitGroup
		var mu sync.Mutex
		var issued []string
		for range parallel {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if status, access, _ := b.refresh(id, refresh); status == 200 {
					mu.Lock()
					issued = append(issued, access)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		alive := 0
		for _, access := range issued {
			if e.mcpStatus(t, access) == 200 {
				alive++
			}
		}
		if len(issued) != 2 || (parallel == 2 && alive != 1) || (parallel > 2 && alive != 0) {
			t.Fatalf("parallel %d: issued %d, alive %d", parallel, len(issued), alive)
		}
	}
}

func TestAudienceSeparationAndRevocation(t *testing.T) {
	e := newEnv(t)
	public := serve(t, e.pool, e.ids, domain.AudiencePublic, nil)
	id, access, refresh := e.connect(t, "eva")

	if public.mcpStatus(t, access) != 401 {
		t.Fatal("private token accepted on the public listener")
	}
	if status, _ := public.browser(t).api("/oauth/token", refreshForm(id, refresh)); status != 400 {
		t.Fatal("private refresh token accepted on the public listener")
	}
	// A code from one listener cannot be redeemed on the other.
	b := e.browser(t)
	q := b.approve(e.authorizeURL(id, callback), "eva")
	if status, _ := public.browser(t).api("/oauth/token", codeForm(id, callback, q.Get("code"))); status != 400 {
		t.Fatal("code crossed listeners")
	}
	pubID, pubAccess, _ := public.connect(t, "adam")
	if pubID == "" || e.mcpStatus(t, pubAccess) != 401 || public.mcpStatus(t, pubAccess) != 200 {
		t.Fatal("public token")
	}

	// Revocation endpoint.
	_, access2, refresh2 := e.connect(t, "eva")
	_ = access2
	conns, err := e.ids.ListConnections(ctx, nil, "eva")
	if err != nil {
		t.Fatal(err)
	}
	// Somebody else's client id does not revoke.
	b.api("/oauth/revoke", url.Values{"client_id": {id}, "token": {refresh2}})
	if e.mcpStatus(t, access2) != 200 {
		t.Fatal("foreign client revoked a token")
	}
	b.api("/oauth/revoke", url.Values{"client_id": {id}, "token": {refresh}})
	if e.mcpStatus(t, access) != 401 {
		t.Fatal("revoked token still works")
	}
	// Revoking the connection in the hub works mid-session.
	for _, c := range conns {
		if c.Kind == domain.ConnOAuth {
			if err := e.ids.RevokeConnection(ctx, nil, c.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	if e.mcpStatus(t, access2) != 401 {
		t.Fatal("revoked connection still works")
	}
}

func TestOpenRedirectAttempts(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	for _, uri := range []string{
		"https://evil.example/cb", "http://claude.ai/cb", "https://claude.ai.evil.example/cb", "https://claude.ai@evil.example/cb",
		"https://claude.ai:8443/cb", "http://127.0.0.1.evil.example/cb", "javascript:alert(1)", "https://claude.ai/cb#x", "//evil.example/cb",
	} {
		res, err := http.Post(e.url+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["`+uri+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 400 && res.StatusCode != 429 {
			t.Error("registered", uri, res.StatusCode)
		}
		e.s.registerLimit = newIPLimiter(100, 100)
	}
	id := e.register(t, "https://claude.ai/api/mcp/auth_callback")
	b.approve(e.authorizeURL(id, "https://claude.ai/api/mcp/auth_callback"), "adam")
	for _, uri := range []string{"https://evil.example/cb", "https://claude.ai/other", "", callback} {
		p := b.get(e.authorizeURL(id, uri, "response_type", "bad"))
		if p.status != 400 || p.location != "" {
			t.Error(uri, p.status, p.location)
		}
	}
	for _, target := range []string{"https://evil.example/", "//evil.example", "/\\evil.example", "/\t/evil.example", "evil", "javascript:alert(1)", ""} {
		p := b.post("/oauth/login", url.Values{"name": {"adam"}, "password": {password}, "return_to": {target}})
		if p.status != 303 || p.location != "/" {
			t.Errorf("return_to %q -> %d %q", target, p.status, p.location)
		}
	}
	if p := b.post("/oauth/login", url.Values{"name": {"adam"}, "password": {password}, "return_to": {"/memories?q=a"}}); p.location != "/memories?q=a" {
		t.Error(p.location)
	}
}

func TestConsentAndLoginProtection(t *testing.T) {
	e := newEnv(t)
	id := e.register(t, callback)
	b := e.browser(t)
	p := b.consentForm(e.authorizeURL(id, callback), "eva")
	for _, want := range []string{"Test", "127.0.0.1:7777", "eva", "Soukromé", "Povolit"} {
		if !strings.Contains(p.body, want) {
			t.Error("consent page lacks", want)
		}
	}
	form := hidden(p.body)
	form.Set("decision", "allow")
	if r := b.post("/oauth/authorize", form, "Sec-Fetch-Site", "cross-site"); r.status != 403 {
		t.Fatal("cross-site consent accepted", r.status)
	}
	if r := b.post("/oauth/authorize", form, "Origin", "https://evil.example"); r.status != 403 {
		t.Fatal("foreign origin consent accepted", r.status)
	}
	// Another account logged in meanwhile: the old form must not apply to it.
	b.post("/oauth/login", url.Values{"name": {"adam"}, "password": {password}})
	if r := b.post("/oauth/authorize", form); r.status != 401 || r.location != "" {
		t.Fatal(r.status, r.location)
	}
	// Without a session nothing is issued.
	if r := e.browser(t).post("/oauth/authorize", form); r.status != 401 {
		t.Fatal(r.status)
	}

	// Lockout is reported, then per-address limiting kicks in.
	wrong := url.Values{"name": {"eva"}, "password": {"spatne-heslo-spatne"}}
	statuses := map[int]int{}
	for range 6 {
		statuses[b.post("/oauth/login", wrong).status]++
	}
	if statuses[401] != 5 || statuses[429] != 1 {
		t.Fatal(statuses)
	}
	e.s.loginLimit = newIPLimiter(0.001, 1)
	b.post("/oauth/login", wrong)
	// CF-Connecting-IP is ignored on the private listener.
	if r := b.post("/oauth/login", url.Values{"name": {"adam"}, "password": {password}}, "CF-Connecting-IP", "203.0.113.9"); r.status != 429 {
		t.Fatal(r.status)
	}
	req, _ := http.NewRequest("GET", "/", nil)
	req.RemoteAddr = "10.0.0.1:1"
	req.Header.Set("CF-Connecting-IP", "203.0.113.9")
	public := serve(t, e.pool, e.ids, domain.AudiencePublic, nil)
	if public.s.clientIP(req) != "203.0.113.9" || e.s.clientIP(req) != "10.0.0.1" {
		t.Fatal("client ip")
	}
}

func TestSessionCookie(t *testing.T) {
	pool := dbtest.New(t)
	names := map[string]bool{}
	for _, secure := range []bool{false, true} {
		for _, work := range []bool{false, true} {
			s, err := New(Config{Pool: pool, Identity: identity.New(pool), Audience: domain.AudiencePrivate,
				BaseURL: "http://127.0.0.1:8470", SecureCookies: secure, WorkRealm: work})
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			s.SetSession(w, "tok", secure)
			c := w.Result().Cookies()[0]
			if c.Secure != secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" ||
				strings.HasPrefix(c.Name, "__Host-") != secure || strings.Contains(c.Name, "work") != work {
				t.Fatal(c)
			}
			names[c.Name], names[s.cookieName(oidcCookie)] = true, true
			r := httptest.NewRequest("GET", "/", nil)
			r.AddCookie(c)
			if s.SessionToken(r) != "tok" {
				t.Fatal("token not read back")
			}
			// A cookie planted under the unprefixed name is never read.
			if secure {
				r = httptest.NewRequest("GET", "/", nil)
				r.AddCookie(&http.Cookie{Name: strings.TrimPrefix(c.Name, "__Host-"), Value: "planted"})
				if s.SessionToken(r) != "" {
					t.Fatal("fell back to a cookie without the prefix")
				}
			}
		}
	}
	if len(names) != 8 {
		t.Fatal("family and work cookies must differ:", names)
	}
}

func TestInvitePageWarnsAboutRecovery(t *testing.T) {
	base := newEnv(t)
	idp := fakeIssuer(t, new(string))
	e := serve(t, base.pool, base.ids, domain.AudiencePrivate, &OIDCConfig{Issuer: idp.URL, ClientID: "hub"})
	invite, _, err := e.ids.CreateInvite(ctx, nil, "eva", 0)
	if err != nil {
		t.Fatal(err)
	}
	if p := e.browser(t).get(e.s.OIDCInviteURL(invite)); !strings.Contains(p.body, "odvolají všechna") {
		t.Fatal("no warning for an enrolled account")
	}
}

func TestMetadata(t *testing.T) {
	e := newEnv(t)
	get := func(path string) map[string]any {
		res, err := http.Get(e.url + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 || res.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatal(path, res.Status)
		}
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return out
	}
	for _, p := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		m := get(p)
		if m["resource"] != e.url+"/mcp" || m["authorization_servers"].([]any)[0] != e.url {
			t.Fatal(m)
		}
	}
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"} {
		if m := get(p); m["issuer"] != e.url || m["authorization_response_iss_parameter_supported"] != true || m["jwks_uri"] != nil {
			t.Fatal(m)
		}
	}
	req, _ := http.NewRequest("OPTIONS", e.url+"/oauth/token", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != 204 {
		t.Fatal(res, err)
	}
}

func TestRegistrationBound(t *testing.T) {
	e := newEnv(t)
	e.s.registerLimit = newIPLimiter(1000, 1000)
	if _, err := e.pool.Exec(ctx, `INSERT INTO oauth_clients(id,name,redirect_uris)
		SELECT 'hubcl_'||g, 'x', ARRAY['http://localhost/cb'] FROM generate_series(1,$1) g`, maxDynamicClients); err != nil {
		t.Fatal(err)
	}
	res, err := http.Post(e.url+"/oauth/register", "application/json", strings.NewReader(`{"redirect_uris":["`+callback+`"]}`))
	if err != nil || res.StatusCode != 429 {
		t.Fatal(res.Status, err)
	}
	// Old never-used registrations are removed to make room.
	if _, err := e.pool.Exec(ctx, `UPDATE oauth_clients SET created_at=now()-interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	e.register(t, callback)
	var n int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM oauth_clients`).Scan(&n)
	if n > maxDynamicClients {
		t.Fatal(n)
	}
}

func TestPublicIP(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "::1", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "fe80::1",
		"100.64.0.1", "fc00::1", "fd12::1", "0.0.0.0", "::", "224.0.0.1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::", "255.255.255.255"} {
		if publicIP(netip.MustParseAddr(a)) {
			t.Error("allowed", a)
		}
	}
	for _, a := range []string{"1.1.1.1", "93.184.216.34", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(a)) {
			t.Error("blocked", a)
		}
	}
}

func TestClientMetadataDocument(t *testing.T) {
	e := newEnv(t)
	var hits sync.Map
	var doc *httptest.Server
	doc = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Store(r.URL.Path, true)
		body := map[string]any{"client_id": doc.URL + r.URL.Path, "client_name": "Meta", "redirect_uris": []string{"http://localhost/callback"}, "token_endpoint_auth_method": "none"}
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/client", http.StatusFound)
			return
		case "/big":
			body["client_name"] = strings.Repeat("x", maxDocumentBytes)
		case "/liar":
			body["client_id"] = doc.URL + "/client"
		case "/secret":
			body["token_endpoint_auth_method"] = "client_secret_post"
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer doc.Close()
	pool := x509.NewCertPool()
	pool.AddCert(doc.Certificate())
	e.s.cimdTLS = &tls.Config{RootCAs: pool}

	b := e.browser(t)
	redirect := "http://localhost:5555/callback"
	// Anonymous callers trigger no fetch at all.
	b.get(e.authorizeURL(doc.URL+"/client", redirect))
	if _, fetched := hits.Load("/client"); fetched {
		t.Fatal("fetched without a session")
	}
	// Loopback is blocked by the real guard.
	p := b.consentForm(e.authorizeURL(doc.URL+"/client", redirect), "adam")
	if _, fetched := hits.Load("/client"); fetched || p.status != 400 {
		t.Fatal("SSRF guard did not block loopback", p.status)
	}
	e.s.allowIP = func(netip.Addr) bool { return true }
	for _, path := range []string{"/redirect", "/big", "/liar", "/secret", "/"} {
		if p := b.get(e.authorizeURL(doc.URL+path, redirect)); p.status != 400 || p.location != "" {
			t.Error(path, p.status, p.location)
		}
	}
	id := doc.URL + "/client"
	q := b.approve(e.authorizeURL(id, redirect), "adam")
	if status, tok := b.api("/oauth/token", codeForm(id, redirect, q.Get("code"))); status != 200 {
		t.Fatal(status, tok)
	}
}

// fakeIssuer approves every request. authTime, when given, is what it says
// about when the person last entered their credentials there.
func fakeIssuer(t *testing.T, subject *string, authTime ...*int64) *httptest.Server {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	pending := map[string]url.Values{}
	var ts *httptest.Server
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": ts.URL, "authorization_endpoint": ts.URL + "/auth",
				"token_endpoint": ts.URL + "/token", "jwks_uri": ts.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "1", Algorithm: "RS256", Use: "sig"}}})
		case "/auth":
			q := r.URL.Query()
			code := identity.NewToken("")
			pending[code] = q
			http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+q.Get("state"), http.StatusFound)
		case "/token":
			q := pending[r.FormValue("code")]
			if q == nil || challenge(r.FormValue("code_verifier")) != q.Get("code_challenge") {
				w.WriteHeader(400)
				return
			}
			claims, _ := json.Marshal(map[string]any{"iss": ts.URL, "aud": "hub", "sub": *subject, "nonce": q.Get("nonce"),
				"exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()})
			if len(authTime) > 0 && *authTime[0] != 0 {
				claims = append(claims[:len(claims)-1], fmt.Sprintf(`,"auth_time":%d}`, *authTime[0])...)
			}
			signed, _ := signer.Sign(claims)
			compact, _ := signed.CompactSerialize()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": compact})
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestExternalIssuer(t *testing.T) {
	base := newEnv(t)
	subject := "sub-eva"
	idp := fakeIssuer(t, &subject)
	e := serve(t, base.pool, base.ids, domain.AudiencePrivate, &OIDCConfig{Issuer: idp.URL, ClientID: "hub", ClientSecret: "s", Name: "Rodinné SSO"})
	// through sends the browser to the issuer and returns the callback URL.
	through := func(b *browser, p page) string {
		t.Helper()
		if p.status != 303 || !strings.HasPrefix(p.location, idp.URL+"/auth?") {
			t.Fatal(p.status, p.location, p.body)
		}
		return b.get(p.location).location
	}

	// An unknown subject gets no account, whatever it is called.
	b := e.browser(t)
	p := b.get(through(b, b.get("/oauth/oidc/start?return_to=/memories")))
	if p.status != 401 || !strings.Contains(p.body, "propojený") {
		t.Fatal(p.status, p.body)
	}

	invite, _, err := e.ids.CreateInvite(ctx, nil, "eva", 0)
	if err != nil {
		t.Fatal(err)
	}
	path := e.s.OIDCInviteURL(invite)
	if p := b.get(path); p.status != 200 || !strings.Contains(p.body, "Rodinné SSO") {
		t.Fatal(p.status)
	}
	back := through(b, b.post(path, nil))
	// The state is bound to the browser that started the login.
	if p := e.browser(t).get(back); p.status != 401 {
		t.Fatal("callback accepted in another browser", p.status)
	}
	if p := b.get(back); p.status != 303 || p.location != "/" {
		t.Fatal(p.status, p.body)
	}
	if p := b.get(back); p.status != 401 {
		t.Fatal("state reused", p.status)
	}
	if p := b.get(path); p.status != 404 {
		t.Fatal("invite reusable", p.status)
	}
	b2 := e.browser(t)
	p = b2.get(through(b2, b2.get("/oauth/oidc/start?return_to=/memories")))
	if p.status != 303 || p.location != "/memories" {
		t.Fatal(p.status, p.location, p.body)
	}
	u, _ := url.Parse(e.url)
	r := &http.Request{Header: http.Header{}}
	for _, c := range b2.c.Jar.Cookies(u) {
		r.AddCookie(c)
	}
	id, err := e.ids.Authenticate(ctx, e.s.SessionToken(r), domain.AudiencePrivate)
	if err != nil || id.Principal.Name != "eva" {
		t.Fatal(id, err)
	}
}

// Signing in again asks the provider for the person's credentials, and a
// session the provider answered from an old sign-in does not count as recent.
func TestExternalSignInAgain(t *testing.T) {
	base := newEnv(t)
	subject, authTime := "sub-eva", int64(0)
	idp := fakeIssuer(t, &subject, &authTime)
	e := serve(t, base.pool, base.ids, domain.AudiencePrivate, &OIDCConfig{Issuer: idp.URL, ClientID: "hub", ClientSecret: "s"})
	invite, _, err := e.ids.CreateInvite(ctx, nil, "eva", 0)
	if err != nil {
		t.Fatal(err)
	}
	b := e.browser(t)
	b.get(b.get(b.post(e.s.OIDCInviteURL(invite), nil).location).location)
	if _, err := base.pool.Exec(ctx, `DELETE FROM local_credentials`); err != nil {
		t.Fatal(err)
	}
	signIn := func(query string) (url.Values, bool) {
		t.Helper()
		p := b.get("/oauth/oidc/start?return_to=/memories" + query)
		asked, err := url.Parse(p.location)
		if err != nil {
			t.Fatal(err)
		}
		if p = b.get(b.get(p.location).location); p.status != 303 || p.location != "/memories" {
			t.Fatal(p.status, p.location, p.body)
		}
		u, _ := url.Parse(e.url)
		r := &http.Request{Header: http.Header{}}
		for _, c := range b.c.Jar.Cookies(u) {
			r.AddCookie(c)
		}
		id, err := e.ids.Authenticate(ctx, e.s.SessionToken(r), domain.AudiencePrivate)
		if err != nil {
			t.Fatal(err)
		}
		_, recent, err := e.ids.ExternalSignIn(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return asked.Query(), recent
	}
	if q, recent := signIn(""); q.Has("prompt") || q.Has("max_age") || recent {
		t.Error("an ordinary login forces the credentials or counts without auth_time", q, recent)
	}
	// Asked to authenticate again (max_age=0) a provider must say when it did.
	if _, recent := signIn("&reauth=1"); recent {
		t.Error("a sign-in without auth_time counts as recent")
	}
	authTime = time.Now().Unix()
	if q, recent := signIn("&reauth=1"); q.Get("prompt") != "login" || q.Get("max_age") != "0" || !recent {
		t.Error(q, recent)
	}
	authTime = time.Now().Add(-time.Hour).Unix()
	if _, recent := signIn("&reauth=1"); recent {
		t.Error("an hour old sign-in counts as recent")
	}
}

// Consent sent while the session is being revoked must not yield a code.
func TestConsentDuringRevocation(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	page := b.consentForm(e.authorizeURL(e.register(t, callback), callback), "eva")
	form := hidden(page.body)
	form.Set("decision", "allow")
	form.Set("password", password)
	tx, err := e.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `UPDATE connections SET revoked_at=now() WHERE kind='session'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- b.post("/oauth/authorize", form).status }()
	select {
	case status := <-done:
		t.Fatal("answered without waiting for the revocation", status)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status := <-done; status != http.StatusUnauthorized {
		t.Fatal(status)
	}
	var codes int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM oauth_codes`).Scan(&codes); err != nil || codes != 0 {
		t.Fatal(codes, err)
	}
}

// ageSession moves the sign-in of every web session into the past; the last
// activity stays untouched, which must not count.
func (e *env) ageSession(t *testing.T, age time.Duration) {
	t.Helper()
	_, err := e.pool.Exec(ctx, `UPDATE connections SET created_at=now()-make_interval(secs => $1), last_used_at=now()
		WHERE kind='session'`, age.Seconds())
	if err != nil {
		t.Fatal(err)
	}
}

func TestConsentRightAfterSignInNeedsNoPassword(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	u := e.authorizeURL(e.register(t, callback), callback)
	page := b.consentForm(u, "eva")
	if strings.Contains(page.body, `name="password"`) {
		t.Fatal("asked twice", page.body)
	}
	e.ageSession(t, identity.RecentSignIn-time.Minute)
	if body := b.get(u).body; strings.Contains(body, `name="password"`) {
		t.Fatal("asked within the limit", body)
	}
	form := hidden(page.body)
	form.Set("decision", "allow")
	if p := b.post("/oauth/authorize", form); !strings.Contains(p.location, "code=") {
		t.Fatal(p.status, p.location, p.body)
	}
}

func TestConsentNeedsThePassword(t *testing.T) {
	e := newEnv(t)
	b := e.browser(t)
	u := e.authorizeURL(e.register(t, callback), callback)
	// The form is from a fresh session; whoever submits it later has to know
	// the password.
	form := hidden(b.consentForm(u, "eva").body)
	form.Set("decision", "allow")
	e.ageSession(t, identity.RecentSignIn+time.Minute)
	if body := b.get(u).body; !strings.Contains(body, `name="password"`) {
		t.Fatal("no password field past the limit", body)
	}
	for _, guess := range []string{"", "spatne-heslo-123"} {
		form.Set("password", guess)
		p := b.post("/oauth/authorize", form)
		if p.status != http.StatusBadRequest || !strings.Contains(p.body, `name="password"`) {
			t.Fatal(guess, p.status, p.location, p.body)
		}
	}
	form.Set("password", password)
	if p := b.post("/oauth/authorize", form); !strings.Contains(p.location, "code=") {
		t.Fatal(p.status, p.location, p.body)
	}
	// Wrong guesses count towards the same pause as wrong logins.
	form.Set("password", "spatne-heslo-123")
	for range 5 {
		b.post("/oauth/authorize", form)
	}
	form.Set("password", password)
	if p := b.post("/oauth/authorize", form); p.status != http.StatusTooManyRequests || p.location != "" {
		t.Fatal("not paused", p.status, p.location)
	}
}
