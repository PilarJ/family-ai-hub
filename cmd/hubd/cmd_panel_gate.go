package main

// "hubd panel-gate" is the only service of the Hub published in the home
// network: internal/panelgate in front of the private listener.

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/panelgate"
)

const (
	// The health of the gate is inside its container, not a path on the port.
	gateHealthAddr = "127.0.0.1:8475"
	gateTLSDir     = "/panel-tls"          // its key; a volume of its own
	gatePublicCert = "/panel-cert/tls.crt" // read by api, to show the fingerprint
)

func init() {
	commands["panel-gate"] = command{i18n.T("brána panelu do domácí sítě"), func(ctx context.Context, _ []string) error {
		return runPanelGate(ctx)
	}}
}

func runPanelGate(ctx context.Context) error {
	env := func(name, fallback string) string {
		if v := os.Getenv(name); v != "" {
			return v
		}
		return fallback
	}
	// Set when the private listener of the Hub speaks TLS.
	scheme := "http"
	if os.Getenv("HUB_GATE_UPSTREAM_TLS") != "" {
		scheme = "https"
	}
	gate, err := panelgate.New(env("HUB_GATE_UPSTREAM", scheme+"://api:8080"))
	if err != nil {
		return err
	}
	cert, err := panelgate.Certificate(env("HUB_GATE_TLS_DIR", gateTLSDir), env("HUB_GATE_PUBLIC_CERT_FILE", gatePublicCert), time.Now())
	if err != nil {
		return fmt.Errorf(i18n.T("certifikát brány: %w"), err)
	}
	l, err := net.Listen("tcp", env("HUB_LISTEN", ":8474"))
	if err != nil {
		return fmt.Errorf(i18n.T("brána nemůže naslouchat: %w"), err)
	}
	health := &http.Server{Addr: gateHealthAddr, ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })}
	go func() {
		if err := health.ListenAndServe(); err != http.ErrServerClosed {
			slog.Error("panel gate health", "err", err)
		}
	}()
	defer health.Close()
	slog.Info("panel gate listening", "addr", l.Addr().String())
	return panelgate.Serve(ctx, l, cert, gate)
}
