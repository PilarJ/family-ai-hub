package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/oauth"
	"familyhub/internal/settings"
)

// The public listener follows tunnel.json without a restart.
func TestPublicSwitch(t *testing.T) {
	pool := dbtest.New(t)
	accounts := identity.New(pool)
	dir := settings.Dir(t.TempDir())
	cached := settings.NewCached("tunnel", 0, dir.Tunnel)
	p := &publicSwitch{tunnel: cached.Get, build: func(base string) (http.Handler, error) {
		as, err := oauth.New(oauth.Config{Pool: pool, Identity: accounts, Audience: domain.AudiencePublic, BaseURL: base, SecureCookies: true})
		if err != nil {
			return nil, err
		}
		return httpapi.NewPublic(httpapi.Deps{Auth: accounts, OAuthRoutes: as.Routes, BaseURL: base, Audience: domain.AudiencePublic}), nil
	}}
	get := func(path string) (int, string) {
		w := httptest.NewRecorder()
		p.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code, w.Body.String()
	}
	const metadata = "/.well-known/oauth-authorization-server"
	off := func() {
		t.Helper()
		for _, path := range []string{metadata, "/mcp", "/oauth/login", "/static/style.css", "/healthz"} {
			if code, _ := get(path); code != http.StatusNotFound {
				t.Fatalf("%s answers %d while off", path, code)
			}
		}
	}
	off()
	for _, address := range []string{"https://hub.example.cz", "https://other.example.cz"} {
		if err := dir.SaveTunnel(settings.Tunnel{PublicURL: address, Enabled: true}); err != nil {
			t.Fatal(err)
		}
		code, body := get(metadata)
		if code != 200 || !strings.Contains(body, `"issuer":"`+address+`"`) {
			t.Fatal(code, body)
		}
		if err := checkPublic(context.Background(), p, address); err != nil {
			t.Fatal(err)
		}
		if err := checkPublic(context.Background(), p, "https://wrong.example.cz"); err == nil {
			t.Fatal("check accepts another address")
		}
	}
	if err := dir.SaveTunnel(settings.Tunnel{PublicURL: "https://hub.example.cz"}); err != nil {
		t.Fatal(err)
	}
	off()
}

func TestTunnelRefusesDemo(t *testing.T) {
	t.Setenv("HUB_SETTINGS_DIR", t.TempDir())
	t.Setenv("HUB_DEMO", "true")
	t.Setenv("HUB_LISTEN", "127.0.0.1:0")
	if err := runTunnel(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "demo") {
		t.Fatal(err)
	}
}
