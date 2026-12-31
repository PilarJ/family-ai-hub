package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"time"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/httpapi"
	"familyhub/internal/mcpapi"
	"familyhub/internal/settings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const connectSweepInterval = 30 * time.Second

// connectServers sets up other MCP servers for a family listener. It returns
// nil when no gateway is configured: the feature is then off.
func connectServers(ctx context.Context, cfg serveConfig, pool *pgxpool.Pool, publicURL func() string, on func(context.Context) domain.Parts, deps *httpapi.Deps, tools *mcpapi.Config) (*connect.Service, error) {
	if cfg.listener == listenerWork || cfg.gatewayURL == "" {
		return nil, nil
	}
	c := connect.Config{Pool: pool, SecretKey: cfg.secretKey, Gateway: gwapi.New(cfg.gatewayURL, cfg.gatewayKey),
		BaseURL: cfg.baseURL, PublicURL: publicURL}
	// Only the private process shares settings/host with the helper.
	if cfg.listener == listenerPrivate && cfg.settingsDir != "" {
		c.AppDir = apps.Dir(filepath.Join(cfg.settingsDir, "host"))
	}
	if on != nil {
		c.On = func(ctx context.Context) bool { return on(ctx).MCP }
		if cfg.settingsDir != "" {
			c.On, c.Since = mcpRecord(settings.Dir(cfg.settingsDir))
		}
	}
	service, err := connect.New(c)
	if err != nil {
		return nil, err
	}
	if err := service.Announce(ctx); err != nil {
		return nil, err
	}
	metrics := deps.ExtraMetrics
	deps.ExtraMetrics = func(ctx context.Context, w io.Writer) error {
		return errors.Join(metrics(ctx, w), service.Metrics(ctx, w))
	}
	tools.Foreign = service
	return service, nil
}

// withClientMetadata adds the client ID metadata document to the public
// listener's OAuth routes.
func withClientMetadata(service *connect.Service, routes func(*http.ServeMux)) func(*http.ServeMux) {
	if service == nil {
		return routes
	}
	return func(mux *http.ServeMux) {
		routes(mux)
		mux.HandleFunc("GET "+connect.ClientMetadataPath, service.ClientMetadata)
	}
}

// connectSweep has its own loop: revoking tokens waits for other servers and
// must not delay the work queue.
func connectSweep(ctx context.Context, service *connect.Service) {
	ticker := time.NewTicker(connectSweepInterval)
	defer ticker.Stop()
	for {
		if err := service.Sweep(ctx); err != nil && ctx.Err() == nil {
			mcpapi.PublicError(ctx, "connect sweep", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// mcpRecord is whether the part "mcp" is on and since when, as the owner's
// record says at this moment.
func mcpRecord(dir settings.Dir) (func(context.Context) bool, func(context.Context) time.Time) {
	record := settings.NewMCPSwitch(dir)
	return func(context.Context) bool { on, _ := record.Read(); return on },
		func(context.Context) time.Time { _, since := record.Read(); return since }
}
