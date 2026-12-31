package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"familyhub/internal/netguard"
)

// fakeAS serves the MCP server's metadata and its authorization server.
type fakeAS struct {
	*httptest.Server
	prm, meta map[string]any
	header    string // WWW-Authenticate of the MCP endpoint
	last      url.Values
	basic     [2]string
	tokenCode int
	tokenBody string
}

func newFakeAS(t *testing.T) *fakeAS {
	t.Helper()
	f := &fakeAS{tokenCode: 200, tokenBody: `{"access_token":"at-1","refresh_token":"rt-1","token_type":"Bearer","expires_in":3600,"scope":"cart"}`}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	f.prm = map[string]any{"resource": f.URL + "/mcp", "authorization_servers": []string{f.URL}, "scopes_supported": []string{"cart"}}
	f.meta = map[string]any{
		"issuer": f.URL, "authorization_endpoint": f.URL + "/authorize", "token_endpoint": f.URL + "/token",
		"registration_endpoint": f.URL + "/register", "revocation_endpoint": f.URL + "/revoke",
		"code_challenge_methods_supported": []string{"S256"}, "authorization_response_iss_parameter_supported": true,
	}
	return f
}

func (f *fakeAS) serve(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch r.URL.Path {
	case "/mcp":
		if f.header != "" {
			w.Header().Set("WWW-Authenticate", f.header)
		}
		w.WriteHeader(http.StatusUnauthorized)
	case "/.well-known/oauth-protected-resource/mcp", "/custom-prm":
		reply(200, f.prm)
	case "/.well-known/oauth-authorization-server":
		reply(200, f.meta)
	case "/register":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		reply(201, map[string]any{"client_id": "cid", "token_endpoint_auth_method": "none", "application_type": in["application_type"]})
	case "/token", "/revoke":
		_ = r.ParseForm()
		f.last = r.PostForm
		f.basic[0], f.basic[1], _ = r.BasicAuth()
		if r.URL.Path == "/revoke" {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.tokenCode)
		_, _ = io.WriteString(w, f.tokenBody)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeAS) client() *Client {
	host := strings.TrimPrefix(f.URL, "http://")
	allow := func(hp string) bool { return hp == host }
	return &Client{HTTP: (&netguard.Policy{Allow: allow}).Client(5*time.Second, 1<<20), Allow: allow}
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestDiscover(t *testing.T) {
	f := newFakeAS(t)
	d, err := f.client().Discover(context.Background(), f.URL+"/mcp", false)
	if err != nil {
		t.Fatal(err)
	}
	if d.Issuer != f.URL || d.Resource != f.URL+"/mcp" || d.TokenEndpoint != f.URL+"/token" ||
		!d.IssParameterSupported || len(d.Scopes) != 1 || d.Scopes[0] != "cart" {
		t.Fatalf("%+v", d)
	}
	f.header = `Bearer resource_metadata="` + f.URL + `/custom-prm", scope="a b"`
	d, err = f.client().Discover(context.Background(), f.URL+"/mcp", false)
	if err != nil || len(d.Scopes) != 2 {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestDiscoverRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeAS)
		want   string
	}{
		"other issuer":     {func(f *fakeAS) { f.meta["issuer"] = "https://evil.example" }, "issuer_mismatch"},
		"trailing slash":   {func(f *fakeAS) { f.meta["issuer"] = f.URL + "/" }, "issuer_mismatch"},
		"other resource":   {func(f *fakeAS) { f.prm["resource"] = "https://evil.example/mcp" }, "resource_mismatch"},
		"sibling path":     {func(f *fakeAS) { f.prm["resource"] = f.URL + "/mc" }, "resource_mismatch"},
		"no pkce":          {func(f *fakeAS) { f.meta["code_challenge_methods_supported"] = []string{"plain"} }, "no_pkce"},
		"script authorize": {func(f *fakeAS) { f.meta["authorization_endpoint"] = "javascript:alert(1)" }, "discovery_failed"},
		"plain authorize":  {func(f *fakeAS) { f.meta["authorization_endpoint"] = "http://evil.example/a" }, "discovery_failed"},
		"private AS":       {func(f *fakeAS) { f.prm["authorization_servers"] = []string{"https://127.0.0.1:1"} }, "discovery_failed"},
		"no AS":            {func(f *fakeAS) { f.prm["authorization_servers"] = []string{} }, "discovery_failed"},
	} {
		f := newFakeAS(t)
		tc.change(f)
		if _, err := f.client().Discover(context.Background(), f.URL+"/mcp", false); code(err) != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
}

func TestRegisterExchangeRefreshRevoke(t *testing.T) {
	f := newFakeAS(t)
	ctx, c := context.Background(), f.client()
	reg, err := c.Register(ctx, RegisterRequest{Issuer: f.URL, RedirectURI: "http://127.0.0.1:8080/connections/mcp/callback", ClientName: "Hub"})
	if err != nil || reg.ClientID != "cid" || reg.AuthMethod != "none" {
		t.Fatalf("%+v %v", reg, err)
	}
	verifier, challenge := NewPKCE()
	authURL, err := AuthorizationURL(AuthRequest{Endpoint: f.URL + "/authorize?tenant=1", ClientID: "cid",
		RedirectURI: "http://127.0.0.1/cb", State: NewState(), Challenge: challenge, Resource: f.URL + "/mcp", Scopes: []string{"cart"}})
	u, _ := url.Parse(authURL)
	if err != nil || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("tenant") != "1" ||
		u.Query().Get("resource") != f.URL+"/mcp" || len(verifier) < 43 {
		t.Fatalf("%s %v", authURL, err)
	}

	ex := ExchangeRequest{Issuer: f.URL, Client: reg, Code: "the-code", Verifier: verifier,
		RedirectURI: "http://127.0.0.1/cb", Resource: f.URL + "/mcp", Iss: f.URL}
	tok, err := c.Exchange(ctx, ex)
	if err != nil || tok.AccessToken != "at-1" || tok.RefreshToken != "rt-1" || tok.ExpiresIn != 3600 {
		t.Fatalf("%+v %v", tok, err)
	}
	if f.last.Get("code_verifier") != verifier || f.last.Get("resource") != f.URL+"/mcp" || f.last.Get("client_id") != "cid" {
		t.Fatalf("%v", f.last)
	}
	// Mix-up: the answer came from another authorization server, or says nothing
	// although this one promises to.
	for _, iss := range []string{"https://evil.example", "", f.URL + "/"} {
		bad := ex
		bad.Iss = iss
		f.last = nil
		if _, err := c.Exchange(ctx, bad); code(err) != "iss_mismatch" || f.last != nil {
			t.Fatalf("iss %q: %v sent=%v", iss, err, f.last)
		}
	}

	secret := ClientInfo{ClientID: "c d", ClientSecret: "s/ecret", AuthMethod: "client_secret_basic"}
	if _, err := c.Refresh(ctx, RefreshRequest{Issuer: f.URL, Client: secret, RefreshToken: "rt-1"}); err != nil {
		t.Fatal(err)
	}
	if f.basic != [2]string{"c+d", "s%2Fecret"} || f.last.Get("client_secret") != "" || f.last.Get("refresh_token") != "rt-1" {
		t.Fatalf("%v %v", f.basic, f.last)
	}
	ok, err := c.Revoke(ctx, RevokeRequest{Issuer: f.URL, Client: reg, Token: "rt-1", Hint: "refresh_token"})
	if err != nil || !ok || f.last.Get("token") != "rt-1" {
		t.Fatal(ok, err, f.last)
	}
	delete(f.meta, "revocation_endpoint")
	if ok, err = c.Revoke(ctx, RevokeRequest{Issuer: f.URL, Client: reg, Token: "rt-1"}); ok || err != nil {
		t.Fatal(ok, err)
	}
}

func TestTokenErrorsCarryNoSecrets(t *testing.T) {
	f := newFakeAS(t)
	const secret = "SECRET-refresh-token"
	for body, want := range map[string]string{
		`{"error":"invalid_grant","error_description":"` + secret + `"}`: "invalid_grant",
		`{"error":"` + secret + `"}`:                                     "token_failed",
		"garbage " + secret:                                              "token_failed",
	} {
		f.tokenCode, f.tokenBody = 400, body
		_, err := f.client().Refresh(context.Background(), RefreshRequest{Issuer: f.URL, Client: ClientInfo{ClientID: "c", ClientSecret: secret}, RefreshToken: secret})
		if code(err) != want || strings.Contains(err.Error(), secret) {
			t.Errorf("%q: %v", body, err)
		}
	}
	f.tokenCode, f.tokenBody = 200, `{"access_token":"a b","token_type":"mac"}`
	if _, err := f.client().Refresh(context.Background(), RefreshRequest{Issuer: f.URL, RefreshToken: "r"}); code(err) != "token_failed" {
		t.Fatal(err)
	}
}

// A resource above the server's address covers more than the owner entered.
func TestWiderResourceNeedsTheOwner(t *testing.T) {
	for _, resource := range []string{"", "/"} {
		f := newFakeAS(t)
		f.prm["resource"] = f.URL + resource
		_, err := f.client().Discover(context.Background(), f.URL+"/mcp", false)
		if code(err) != "resource_wider" {
			t.Fatalf("%q: %v", resource, err)
		}
		d, err := f.client().Discover(context.Background(), f.URL+"/mcp", true)
		if err != nil || d.Resource != f.URL+resource {
			t.Fatal(err)
		}
	}
	f := newFakeAS(t)
	f.prm["resource"] = f.URL + "/mcp/"
	if _, err := f.client().Discover(context.Background(), f.URL+"/mcp", false); err != nil {
		t.Fatal(err)
	}
}
