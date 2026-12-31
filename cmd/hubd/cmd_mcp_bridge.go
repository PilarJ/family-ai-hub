package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"slices"

	"familyhub/internal/bridge"
	"familyhub/internal/config"
	"familyhub/internal/i18n"
)

func init() {
	commands["mcp-bridge"] = command{i18n.T("místní stdio MCP program jako HTTP server"), runMCPBridge}
}

// runMCPBridge takes the program and its arguments after "--". They are passed
// on as they are, without a shell.
func runMCPBridge(ctx context.Context, args []string) error {
	var l config.Loader
	listen, key := l.String("HUB_LISTEN", ":8080"), l.Required("HUB_BRIDGE_KEY")
	if err := l.Err(); err != nil {
		return err
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	b, err := bridge.New(bridge.Config{Key: key, Command: slices.Clone(args), Env: os.Environ(), Version: Version})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	slog.Info("mcp bridge started", "listen", listen)
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, b.Handler())}, "", "")
}
