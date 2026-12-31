package main

import (
	"context"
	"familyhub/internal/domain"
	"familyhub/internal/settings"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/connect"
	"familyhub/internal/db/dbtest"
	"familyhub/internal/httpapi"
	"familyhub/internal/mcpapi"
)

func TestConnectServersWiring(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.New(t)
	base := func() httpapi.Deps {
		return httpapi.Deps{OAuthRoutes: func(*http.ServeMux) {}, ExtraMetrics: httpapi.DBMetrics(pool)}
	}
	cfg := serveConfig{listener: listenerPublic, secretKey: make([]byte, 32)}
	public := func() string { return "https://hub.example" }
	deps, tools := base(), mcpapi.Config{}
	// Without a gateway the feature is off.
	if s, err := connectServers(ctx, cfg, pool, public, nil, &deps, &tools); err != nil || s != nil || tools.Foreign != nil {
		t.Fatal(s, err)
	}
	cfg.gatewayURL, cfg.gatewayKey = "http://gateway.invalid", "k"
	private := cfg
	private.listener, private.baseURL = listenerPrivate, "http://hub.home:8080"
	if _, err := connectServers(ctx, private, pool, public, nil, &deps, &tools); err != nil {
		t.Fatal(err)
	}
	deps, tools = base(), mcpapi.Config{}
	service, err := connectServers(ctx, cfg, pool, public, nil, &deps, &tools)
	if err != nil || service == nil || tools.Foreign == nil {
		t.Fatal(service, err)
	}
	// The public listener serves the client metadata with the private address
	// of the callback.
	mux := http.NewServeMux()
	withClientMetadata(service, deps.OAuthRoutes)(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, connect.ClientMetadataPath, nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "http://hub.home:8080"+connect.CallbackPath) {
		t.Fatal(rec.Code, rec.Body.String())
	}
	var metrics strings.Builder
	if err := deps.ExtraMetrics(ctx, &metrics); err != nil || !strings.Contains(metrics.String(), "hubd_mcp_calls_in_flight") {
		t.Fatal(err, metrics.String())
	}
	work := cfg
	work.listener = listenerWork
	if s, _ := connectServers(ctx, work, pool, public, nil, &deps, &tools); s != nil {
		t.Fatal("work realm must not have it")
	}
}

func TestMCPRecord(t *testing.T) {
	dir := settings.Dir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(dir), "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	on, since := mcpRecord(dir)
	ctx := context.Background()
	if on(ctx) || !since(ctx).IsZero() {
		t.Error("on without a record")
	}
	before := time.Now()
	if err := dir.SaveParts(domain.Parts{MCP: true}); err != nil {
		t.Fatal(err)
	}
	if !on(ctx) || since(ctx).Before(before) {
		t.Error("record not followed", on(ctx), since(ctx))
	}
}
