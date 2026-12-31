package main

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"familyhub/internal/config"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"
	"familyhub/internal/tunnel"
)

func init() {
	commands["tunnel"] = command{i18n.T("spouští cloudflared podle nastavení vzdáleného přístupu"), runTunnel}
}

func runTunnel(ctx context.Context, _ []string) error {
	var l config.Loader
	listen := l.String("HUB_LISTEN", ":9101")
	dir := l.Required("HUB_SETTINGS_DIR")
	bin := l.String("HUB_CLOUDFLARED_BIN", "cloudflared")
	statusFile := l.String("HUB_TUNNEL_STATUS_FILE", "")
	demo := l.Bool("HUB_DEMO", false)
	if err := l.Err(); err != nil {
		return err
	}
	if demo {
		return errors.New(i18n.T("demo se do internetu nevystavuje"))
	}
	s := tunnel.New(tunnel.Config{Settings: settings.Dir(dir), Bin: bin, StatusFile: statusFile})

	ctx, stop := context.WithCancel(ctx)
	var supervisor sync.WaitGroup
	supervisor.Go(func() { s.Run(ctx) })
	defer supervisor.Wait() // cloudflared is stopped before the process ends
	defer stop()
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, s.Handler())}, "", "")
}
