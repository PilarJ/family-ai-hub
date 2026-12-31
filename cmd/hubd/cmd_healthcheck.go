package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"time"

	"familyhub/internal/i18n"
)

func init() {
	commands["healthcheck"] = command{i18n.T("ověří běh služby (HEALTHCHECK kontejneru)"), runHealthcheck}
}

func runHealthcheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	target := fs.String("url", "", i18n.T("adresa /healthz; jinak se odvodí z prostředí služby"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		*target = healthURL(os.LookupEnv)
	}
	return checkHealth(ctx, *target)
}

// healthURL derives the loopback address from the environment of the service
// the check runs in, so Compose needs no per-service arguments.
func healthURL(env func(string) (string, bool)) string {
	value := func(name string) string { v, _ := env(name); return v }
	if _, database := env("HUB_DATABASE_URL"); database && value("HUB_BASE_URL") == "" {
		// The public listener keeps health on a separate loopback port.
		return "http://" + publicHealthAddr + "/healthz"
	}
	port := "8080"
	if _, p, err := net.SplitHostPort(value("HUB_LISTEN")); err == nil && p != "" {
		port = p
	}
	scheme := "http"
	if value("HUB_TLS_CERT_FILE") != "" {
		scheme = "https"
	}
	return scheme + "://127.0.0.1:" + port + "/healthz"
}

func checkHealth(ctx context.Context, target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf(i18n.T("neplatná adresa: %w"), err)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	transport := &http.Transport{}
	if ip := net.ParseIP(u.Hostname()); ip != nil && ip.IsLoopback() || u.Hostname() == "localhost" {
		// The certificate names the public address, not loopback.
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	res, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return fmt.Errorf(i18n.T("služba neodpovídá: %w"), err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf(i18n.T("služba hlásí stav %d"), res.StatusCode)
	}
	return nil
}
