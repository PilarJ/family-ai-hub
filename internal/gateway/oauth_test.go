package gateway

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
)

func TestOAuthEndpoints(t *testing.T) {
	logs := captureLogs(t)
	const secret = "SECRET-refresh-token"
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/mcp":
			w.WriteHeader(http.StatusUnauthorized)
		case "/.well-known/oauth-protected-resource/mcp":
			reply(map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
		case "/.well-known/oauth-authorization-server":
			reply(map[string]any{"issuer": base, "authorization_endpoint": base + "/a", "token_endpoint": base + "/t",
				"registration_endpoint": base + "/r", "revocation_endpoint": base + "/v", "code_challenge_methods_supported": []string{"S256"}})
		case "/r":
			w.WriteHeader(201)
			reply(map[string]any{"client_id": "cid"})
		case "/t":
			_ = r.ParseForm()
			if r.PostForm.Get("refresh_token") == secret {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"invalid_grant","error_description":"`+secret+`"}`)
				return
			}
			reply(map[string]any{"access_token": "at", "token_type": "bearer"})
		}
	}))
	defer srv.Close()
	base = srv.URL
	gw := newGateway(t, Config{})
	ctx, tg := context.Background(), target(base+"/mcp")

	d, err := gw.Discover(ctx, gwapi.DiscoverRequest{Target: tg})
	if err != nil || d.Issuer != base || d.Resource != base+"/mcp" {
		t.Fatal(err, d)
	}
	reg, err := gw.Register(ctx, gwapi.RegisterRequest{Target: tg, RegisterRequest: oauth.RegisterRequest{Issuer: base, RedirectURI: "http://127.0.0.1/cb", ClientName: "Hub"}})
	if err != nil || reg.ClientID != "cid" {
		t.Fatal(err, reg)
	}
	tok, err := gw.Exchange(ctx, gwapi.ExchangeRequest{Target: tg, ExchangeRequest: oauth.ExchangeRequest{Issuer: base, Client: *reg, Code: "c", Verifier: "v"}})
	if err != nil || tok.AccessToken != "at" {
		t.Fatal(err, tok)
	}
	_, err = gw.Exchange(ctx, gwapi.ExchangeRequest{Target: tg, ExchangeRequest: oauth.ExchangeRequest{Issuer: base, Client: *reg, Code: "c", Iss: "https://evil.example"}})
	wantError(t, err, "iss_mismatch", "")
	_, err = gw.Refresh(ctx, gwapi.RefreshRequest{Target: tg, RefreshRequest: oauth.RefreshRequest{Issuer: base, Client: *reg, RefreshToken: secret}})
	wantError(t, err, "invalid_grant", "")
	if strings.Contains(err.Error(), secret) {
		t.Fatal("secret in error")
	}
	rev, err := gw.Revoke(ctx, gwapi.RevokeRequest{Target: tg, RevokeRequest: oauth.RevokeRequest{Issuer: base, Client: *reg, Token: "rt"}})
	if err != nil || !rev.Revoked {
		t.Fatal(err, rev)
	}
	// Without the permission nothing is reached, neither server nor issuer.
	tg.AllowPrivate = false
	_, err = gw.Discover(ctx, gwapi.DiscoverRequest{Target: tg})
	wantError(t, err, gwapi.CodeInsecureTarget, "")
	public := gwapi.Target{Kind: gwapi.KindRemote, URL: "https://127.0.0.1:1/mcp"}
	_, err = gw.Refresh(ctx, gwapi.RefreshRequest{Target: public, RefreshRequest: oauth.RefreshRequest{Issuer: base, RefreshToken: secret}})
	if err == nil {
		t.Fatal("reached a local issuer")
	}
	if strings.Contains(logs.String(), secret) {
		t.Fatal("secret in logs")
	}
}
