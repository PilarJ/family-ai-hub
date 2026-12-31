package web

// Signing in again at an external provider before an order is confirmed.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/oauth"

	"github.com/go-jose/go-jose/v4"
)

// provider is a synthetic OpenID provider. authTime 0 leaves auth_time out.
type provider struct {
	url      string
	mu       sync.Mutex
	nonce    string
	authTime int64
}

func newProvider(t *testing.T) *provider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: key, KeyID: "1"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &provider{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": p.url, "authorization_endpoint": p.url + "/auth",
				"token_endpoint": p.url + "/token", "jwks_uri": p.url + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "1", Algorithm: "RS256", Use: "sig"}}})
		case "/token":
			claims := map[string]any{"iss": p.url, "aud": "hub", "sub": "sub-adam", "nonce": p.nonce,
				"exp": time.Now().Add(time.Minute).Unix(), "iat": time.Now().Unix()}
			if p.authTime != 0 {
				claims["auth_time"] = p.authTime
			}
			raw, _ := json.Marshal(claims)
			signed, err := signer.Sign(raw)
			if err != nil {
				return
			}
			compact, _ := signed.CompactSerialize()
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "a", "token_type": "Bearer", "id_token": compact})
		}
	}))
	t.Cleanup(ts.Close)
	p.url = ts.URL
	return p
}

func TestMCPExternalSignInAgain(t *testing.T) {
	h := newMCPHub(t)
	path, hash := h.order()
	ctx := context.Background()
	idp := newProvider(t)

	accounts := identity.New(h.pool)
	invite, _, err := accounts.CreateInvite(ctx, h.ids["adam"], "adam", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := accounts.AcceptInviteExternal(ctx, identity.HashToken(invite), idp.url, "sub-adam", domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}
	as, err := oauth.New(oauth.Config{Pool: h.pool, Identity: accounts, Audience: domain.AudiencePrivate, BaseURL: "http://hub.test",
		OIDC: &oauth.OIDCConfig{Issuer: idp.url, ClientID: "hub", ClientSecret: "s"}})
	if err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg
	cfg.Sessions, cfg.SessionToken, cfg.SetSession, cfg.ClearSession = accounts, as.SessionToken, as.SetSession, as.ClearSession
	cfg.ExternalSignIn = accounts.ExternalSignIn
	h.app.h = httpapi.NewPrivate(httpapi.Deps{BaseURL: "http://hub.test", OAuthRoutes: as.Routes, UIRoutes: New(cfg).Routes})

	jar := map[string]string{}
	do := func(method, target string, form url.Values) *httptest.ResponseRecorder {
		var cookies []string
		for name, value := range jar {
			cookies = append(cookies, name+"="+value)
		}
		w := h.do("", method, "http://hub.test"+target, strings.NewReader(form.Encode()), "Cookie", strings.Join(cookies, "; "))
		for _, c := range w.Result().Cookies() {
			if c.MaxAge < 0 {
				delete(jar, c.Name)
			} else {
				jar[c.Name] = c.Value
			}
		}
		return w
	}
	// signIn follows an address of the Hub to the provider and back, and
	// returns where the Hub sends the browser then.
	signIn := func(start string, authTime int64) string {
		t.Helper()
		asked, err := url.Parse(h.to(do(http.MethodGet, start, nil)))
		if err != nil {
			t.Fatal(err)
		}
		idp.mu.Lock()
		idp.nonce, idp.authTime = asked.Query().Get("nonce"), authTime
		idp.mu.Unlock()
		return h.to(do(http.MethodGet, "/oauth/oidc/callback?code=c&state="+url.QueryEscape(asked.Query().Get("state")), nil))
	}
	// refused presses Confirm and returns the way to sign in again.
	refused := func() string {
		t.Helper()
		body := h.status(do(http.MethodPost, path+"/confirm", url.Values{"hash": {hash}}), http.StatusForbidden)
		link := regexp.MustCompile(`href="(/oauth/oidc/start\?reauth=1[^"]*)"`).FindStringSubmatch(body)
		if link == nil || h.orders.Load() != 0 {
			t.Fatal("no way to sign in again, or sent:", body)
		}
		return html.UnescapeString(link[1])
	}

	// An ordinary sign-in the provider may have answered on its own.
	signIn("/oauth/oidc/start?return_to="+url.QueryEscape(path), 0)
	again := refused()
	for _, authTime := range []int64{0, time.Now().Add(-time.Hour).Unix()} {
		back := signIn(again, authTime)
		if back != path+"?reauth=1" {
			t.Fatal("back to", back)
		}
		// Said on the page, with nothing that would send the browser round again.
		body := h.status(do(http.MethodGet, back, nil), http.StatusOK)
		has(t, body, "nepotvrdil, že jste se právě přihlásili", "auth_time")
		lacks(t, body, `action="`+path+`/confirm"`, "/oauth/oidc/start", "refresh.js")
		refused()
	}
	back := signIn(again, time.Now().Unix())
	// Ten minutes later the sign-in still counts for an order.
	h.exec(`UPDATE connections SET created_at=now()-interval '10 minutes' WHERE kind='session'`)
	body := h.status(do(http.MethodGet, back, nil), http.StatusOK)
	has(t, body, `action="`+path+`/confirm"`)
	lacks(t, body, "nepotvrdil")
	h.to(do(http.MethodPost, path+"/confirm", url.Values{"hash": {hash}}))
	if h.orders.Load() != 1 {
		t.Fatal("orders:", h.orders.Load())
	}
}
