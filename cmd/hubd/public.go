package main

// The public listener is always running; the settings decide at runtime whether
// it answers and under which address.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"

	"familyhub/internal/i18n"
	"familyhub/internal/settings"
)

type publicSwitch struct {
	tunnel func() settings.Tunnel
	build  func(publicURL string) (http.Handler, error)

	mu      sync.Mutex
	url     string
	handler http.Handler
}

// current is the handler for the configured address, nil while remote access is off.
func (p *publicSwitch) current() http.Handler {
	t := p.tunnel()
	if !t.Enabled || t.PublicURL == "" {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.url != t.PublicURL {
		h, err := p.build(t.PublicURL)
		if err != nil {
			slog.Error("public listener", "err", err)
			return nil
		}
		p.url, p.handler = t.PublicURL, h
	}
	return p.handler
}

func (p *publicSwitch) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := p.current(); h != nil {
		h.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

type capture struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (c *capture) Header() http.Header { return c.header }
func (c *capture) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
}
func (c *capture) Write(b []byte) (int, error) {
	c.WriteHeader(http.StatusOK)
	return c.body.Write(b)
}

// checkPublic is check_public of scripts/hub.d/ops.sh, run on the handler the
// public listener would serve: what the internet would see once it is on.
func checkPublic(ctx context.Context, h http.Handler, url string) error {
	ask := func(method, path string) (*capture, error) {
		r, err := http.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, http.NoBody)
		if err != nil {
			return nil, err
		}
		r.RemoteAddr = "127.0.0.1:0"
		c := &capture{header: http.Header{}}
		h.ServeHTTP(c, r)
		return c, nil
	}
	for _, m := range []struct{ path, want, problem string }{
		{"/.well-known/oauth-protected-resource/mcp", `"` + url + `/mcp"`, i18n.T("OAuth metadata zdroje neukazují na veřejnou adresu")},
		{"/.well-known/oauth-authorization-server", `"issuer":"` + url + `"`, i18n.T("OAuth metadata serveru neukazují na veřejnou adresu")},
	} {
		c, err := ask(http.MethodGet, m.path)
		if err != nil {
			return err
		}
		if c.status != http.StatusOK || !strings.Contains(c.body.String(), m.want) {
			return errors.New(m.problem)
		}
	}
	c, err := ask(http.MethodPost, "/mcp")
	if err != nil {
		return err
	}
	challenge := `resource_metadata="` + url + `/.well-known/oauth-protected-resource/mcp"`
	if c.status != http.StatusUnauthorized || !strings.Contains(c.header.Get("WWW-Authenticate"), challenge) {
		return errors.New(i18n.T("/mcp bez přihlášení neodpovídá 401 s výzvou"))
	}
	for _, internal := range []struct{ method, path string }{
		{http.MethodGet, "/admin"}, {http.MethodGet, "/settings"}, {http.MethodGet, "/metrics"},
		{http.MethodPost, "/v1/work/claim"}, {http.MethodGet, "/approve/x"},
	} {
		c, err := ask(internal.method, internal.path)
		if err != nil {
			return err
		}
		if c.status != http.StatusNotFound {
			return fmt.Errorf(i18n.T("vnitřní cesta %s není na veřejném listeneru vypnutá"), internal.path)
		}
	}
	return nil
}
