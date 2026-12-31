// Package panelgate is the small door of the Hub into the home network: it
// passes the calls of the Home Assistant integration to the private listener
// and nothing else. It holds no data, keys or settings of the Hub.
// Nothing passes that is not listed here.
package panelgate

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const (
	maxBody    = 64 << 10
	maxAnswer  = 8 << 20 // what the integration reads at most
	maxPending = 16      // requests at once at the Hub
	hubTimeout = 30 * time.Second
)

type route struct {
	method, path string
	query        bool // the integration sends one
}

// routes is what deploy/ha-integration calls; a test keeps the two the same.
var routes = []route{
	{method: "GET", path: "/v1/me"},
	{method: "GET", path: "/v1/panel/summary"},
	{method: "GET", path: "/v1/events", query: true},
	{method: "GET", path: "/v1/energy/recommendation", query: true},
	{method: "POST", path: "/v1/todos"},
	{method: "POST", path: "/v1/todos/{id}/complete"},
	{method: "POST", path: "/v1/list-items"},
	{method: "POST", path: "/v1/list-items/check"},
	{method: "POST", path: "/v1/list-items/uncheck"},
	{method: "POST", path: "/v1/notices/act"},
}

var completePath = regexp.MustCompile(`^/v1/todos/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/complete$`)

// match allows one spelling of a listed path only: nothing encoded, no dot
// segments, no doubled or trailing slashes.
func match(r *http.Request) (route, bool) {
	p := r.URL.Path
	if r.URL.RawPath != "" || r.URL.Opaque != "" || path.Clean(p) != p {
		return route{}, false
	}
	if completePath.MatchString(p) {
		p = "/v1/todos/{id}/complete"
	} else if strings.ContainsAny(p, "{}") {
		return route{}, false
	}
	for _, x := range routes {
		if x.path == p && x.method == r.Method && (x.query || r.URL.RawQuery == "" && !r.URL.ForceQuery) {
			return x, true
		}
	}
	return route{}, false
}

type gate struct {
	upstream *url.URL
	client   *http.Client
	slots    chan struct{}
}

// New passes to the Hub at upstream, an origin. Its certificate is not checked:
// it names the public address of the Hub, not "api", and the way there is a
// network of these two containers alone.
func New(upstream string) (http.Handler, error) {
	u, err := url.Parse(upstream)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" {
		return nil, fmt.Errorf(i18n.T("neplatná adresa Hubu %q"), upstream)
	}
	return &gate{upstream: u, slots: make(chan struct{}, maxPending), client: &http.Client{
		Timeout: hubTimeout,
		Transport: &http.Transport{Proxy: nil, DisableCompression: true, MaxIdleConns: maxPending, MaxIdleConnsPerHost: maxPending,
			IdleConnTimeout: 30 * time.Second, TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// refuse answers in the shape of the Hub's errors, which the integration reads.
// The messages hold nothing that needs escaping.
func refuse(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%q,"message":%q}}`+"\n", code, message)
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	// The log holds the listed path, never what was sent.
	name, status := "unmatched", http.StatusNotFound
	defer func() {
		slog.Info("gate", "route", name, "status", status, "ms", time.Since(start).Milliseconds())
	}()
	no := func(code int, kind, message string) {
		status = code
		refuse(w, code, kind, message)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	to, ok := match(r)
	if !ok {
		no(http.StatusNotFound, "not_found", i18n.T("Nenalezeno."))
		return
	}
	name = to.method + " " + to.path
	auth := r.Header.Get("Authorization")
	if scheme, token, ok := strings.Cut(auth, " "); !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		w.Header().Set("WWW-Authenticate", "Bearer")
		no(http.StatusUnauthorized, "unauthorized", i18n.T("Chybí token panelu."))
		return
	}
	var body []byte
	if r.Method == http.MethodPost {
		var err error
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody)); err != nil {
			var large *http.MaxBytesError
			if errors.As(err, &large) {
				no(http.StatusRequestEntityTooLarge, "too_large", i18n.T("Požadavek je příliš velký."))
			} else {
				no(http.StatusBadRequest, "invalid_input", i18n.T("Požadavek nejde přečíst."))
			}
			return
		}
	}
	select {
	case g.slots <- struct{}{}:
		defer func() { <-g.slots }()
	default:
		w.Header().Set("Retry-After", "1")
		no(http.StatusServiceUnavailable, "unavailable", i18n.T("Brána je přetížená, zkuste to za chvíli."))
		return
	}
	code, kind, answer, err := g.forward(r.Context(), r, body)
	if err != nil {
		// The error of the client quotes the address with its query.
		var cause *url.Error
		if errors.As(err, &cause) {
			err = cause.Err
		}
		slog.Warn("gate: the Hub does not answer", "route", name, "err", err)
		no(http.StatusBadGateway, "unavailable", i18n.T("Hub teď neodpovídá."))
		return
	}
	status = code
	if kind != "" {
		w.Header().Set("Content-Type", kind)
	}
	w.WriteHeader(code)
	_, _ = w.Write(answer)
}

// forward builds a new request: of what the caller sent only three headers and
// the body go on, so a mark or a cookie of theirs never does.
func (g *gate) forward(ctx context.Context, r *http.Request, body []byte) (int, string, []byte, error) {
	target := *g.upstream
	target.Path, target.RawQuery = r.URL.Path, r.URL.RawQuery
	out, err := http.NewRequestWithContext(ctx, r.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return 0, "", nil, errors.New("request cannot be built")
	}
	for _, h := range []string{"Authorization", "Accept", "Content-Type"} {
		if v := r.Header.Get(h); v != "" {
			out.Header.Set(h, v)
		}
	}
	out.Header.Set("User-Agent", "") // none
	out.Header.Set(domain.PanelGateHeader, domain.PanelGateValue)
	res, err := g.client.Do(out)
	if err != nil {
		return 0, "", nil, err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 && res.StatusCode < 400 {
		return 0, "", nil, errors.New("the Hub redirects")
	}
	answer, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer+1))
	if err == nil && len(answer) > maxAnswer {
		err = errors.New("the answer is too large")
	}
	return res.StatusCode, res.Header.Get("Content-Type"), answer, err
}
