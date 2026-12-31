package main

import (
	"context"
	"log/slog"
	"net/http"

	"familyhub/internal/config"
	"familyhub/internal/egress"
	"familyhub/internal/gateway"
	"familyhub/internal/i18n"
)

func init() {
	commands["gateway"] = command{i18n.T("brána k cizím MCP serverům"), runGateway}
	commands["egress"] = command{i18n.T("proxy, přes kterou místní aplikace chodí do sítě"), runEgress}
}

func runGateway(ctx context.Context, _ []string) error {
	var l config.Loader
	listen, key := l.String("HUB_LISTEN", ":8080"), l.Required("HUB_GATEWAY_KEY")
	if err := l.Err(); err != nil {
		return err
	}
	handler, err := gateway.NewHandler(gateway.Config{Key: key, Version: Version})
	if err != nil {
		return err
	}
	slog.Info("gateway started", "listen", listen)
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, handler)}, "", "")
}

func runEgress(ctx context.Context, _ []string) error {
	var l config.Loader
	listen, rules := l.String("HUB_LISTEN", ":8080"), l.Required("HUB_EGRESS_RULES_FILE")
	if err := l.Err(); err != nil {
		return err
	}
	proxy := egress.New(egress.Config{Rules: egress.FileRules(rules)})
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		proxy.Run(ctx)
	}()
	// Run closes the open tunnels, which the server's shutdown does not.
	defer func() { cancel(); <-done }()
	slog.Info("egress proxy started", "listen", listen)
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, proxy)}, "", "")
}
