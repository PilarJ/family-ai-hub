package netguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
)

var (
	// ErrURL means the address is not an acceptable http(s) URL.
	ErrURL = errors.New("netguard: invalid URL")
	// ErrTooLarge means the answers exceeded the byte budget of the client.
	ErrTooLarge = errors.New("netguard: answer is too large")
)

// ParseURL accepts an absolute http(s) URL without credentials and fragment.
func ParseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || (u.Scheme != "https" && u.Scheme != "http") ||
		u.Opaque != "" || u.User != nil || u.Fragment != "" || u.Hostname() == "" || strings.Contains(u.Hostname(), "%") {
		return nil, ErrURL
	}
	if p := u.Port(); p != "" {
		if canonical, ok := CanonicalPort(p); !ok || canonical != p {
			return nil, ErrURL
		}
	}
	// A mapped literal is only ever an attempt to slip past a filter.
	if a, err := netip.ParseAddr(u.Hostname()); err == nil && a.Is4In6() {
		return nil, ErrURL
	}
	return u, nil
}

// HostPort is the canonical "host:port" of a URL.
func HostPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return JoinHostPort(u.Hostname(), port)
}

// Origin is scheme and canonical host:port.
func Origin(u *url.URL) string { return u.Scheme + "://" + HostPort(u) }

// Client returns an HTTP client that reaches only what the policy allows, never
// follows a redirect, ignores proxy variables and reads at most maxBytes of
// response bodies in total. Call CloseIdleConnections when done with it.
func (p *Policy) Client(timeout time.Duration, maxBytes int64) *http.Client {
	transport := func(dial func(context.Context, string, string) (net.Conn, error)) *http.Transport {
		return &http.Transport{
			DialContext:            dial,
			TLSHandshakeTimeout:    10 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
			MaxIdleConnsPerHost:    4,
			IdleConnTimeout:        30 * time.Second,
		}
	}
	t := &guarded{policy: p, tls: transport(p.DialContext), plain: transport(p.dialPlain)}
	t.left.Store(maxBytes)
	return &http.Client{
		Transport:     t,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// dialPlain serves unencrypted requests, which never leave for the internet.
func (p *Policy) dialPlain(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := splitTarget(address)
	if err != nil {
		return nil, err
	}
	list, err := p.Resolve(ctx, host, port)
	if err != nil {
		return nil, err
	}
	for _, a := range list {
		if Classify(a) == Public {
			return nil, ErrBlocked
		}
	}
	return p.DialChecked(ctx, network, port, list)
}

type guarded struct {
	policy     *Policy
	tls, plain *http.Transport
	left       atomic.Int64
}

func (g *guarded) RoundTrip(r *http.Request) (*http.Response, error) {
	t := g.tls
	switch {
	case r.URL.Scheme == "https":
	case r.URL.Scheme == "http" && g.policy.allowed(HostPort(r.URL)):
		t = g.plain
	default:
		if r.Body != nil {
			r.Body.Close()
		}
		return nil, ErrInsecure
	}
	res, err := t.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	res.Body = &budgetBody{ReadCloser: res.Body, left: &g.left}
	return res, nil
}

func (g *guarded) CloseIdleConnections() {
	g.tls.CloseIdleConnections()
	g.plain.CloseIdleConnections()
}

type budgetBody struct {
	io.ReadCloser
	left *atomic.Int64
}

func (b *budgetBody) Read(p []byte) (int, error) {
	// One byte beyond the budget tells an exact fit from an overflow.
	if max := b.left.Load() + 1; max < 1 {
		return 0, ErrTooLarge
	} else if int64(len(p)) > max {
		p = p[:max]
	}
	n, err := b.ReadCloser.Read(p)
	if b.left.Add(-int64(n)) < 0 {
		return 0, ErrTooLarge
	}
	return n, err
}
