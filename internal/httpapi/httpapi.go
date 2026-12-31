// Package httpapi assembles the HTTP listeners: REST, the worker API, MCP and
// the middleware in front of them. It holds no authorization rules of its own
// beyond tool permissions; object rights live in the domain services.
package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/mcpapi"
	"familyhub/internal/ops"
	"familyhub/internal/ui"
)

type Deps struct {
	Auth     domain.Authenticator
	Memories domain.Memories
	Tasks    domain.Tasks
	Work     domain.WorkQueue
	Home     domain.Home
	// Modules are the operations of the family modules; nil in the work realm.
	Modules *ops.Runner
	// WorkInvoices is used by the work listener only.
	WorkInvoices mcpapi.InvoiceSummarizer

	OAuthRoutes func(*http.ServeMux)
	UIRoutes    func(*http.ServeMux)
	MCP         http.Handler

	BaseURL      string // public origin of this listener, without a path
	Audience     domain.Audience
	MetricsToken string
	Ping         func(context.Context) error
	// ExtraMetrics appends Prometheus text, e.g. DBMetrics. Optional.
	ExtraMetrics func(context.Context, io.Writer) error
	Location     *time.Location // nil = Europe/Prague
	Demo         bool
	Version      string
	// Parts tells which optional parts are on; nil means all.
	Parts func() domain.Parts
	// PanelOn tells whether the panel gate is switched on; nil means yes. What
	// comes marked from the gate is refused while it is not.
	PanelOn func() bool
}

type server struct {
	Deps
	base    *url.URL
	metrics *metrics
	slots   chan struct{}
	// taskPath is the prefix under which this listener serves a task's detail:
	// the web page, the REST resource, or "" where neither exists.
	taskPath string
}

const maxConcurrent = 64

func newServer(d Deps) *server {
	base, err := url.Parse(d.BaseURL)
	if err != nil {
		base = &url.URL{} // nothing but loopback will pass the host check
	}
	d.BaseURL = strings.TrimRight(d.BaseURL, "/")
	if d.Location == nil {
		if d.Location, err = time.LoadLocation("Europe/Prague"); err != nil {
			d.Location = time.UTC
		}
	}
	return &server{Deps: d, base: base, metrics: newMetrics(), slots: make(chan struct{}, maxConcurrent)}
}

func (s *server) webMux(withUI bool) *http.ServeMux {
	mux := http.NewServeMux()
	if s.OAuthRoutes != nil {
		s.OAuthRoutes(mux)
	}
	if withUI && s.UIRoutes != nil {
		s.UIRoutes(mux)
	}
	return mux
}

// NewPrivate serves the home network: everything.
func NewPrivate(d Deps) http.Handler {
	s := newServer(d)
	s.taskPath = "/tasks/"
	api := s.apiMux(s.userRoutes(), s.moduleRoutes(), s.nodeRoutes())
	ops := s.mux(s.opsRoutes())
	web := s.webMux(true)
	mcp := s.mcpEndpoint()
	static := staticHandler()
	return s.wrap(s.checkHost(func(w http.ResponseWriter, r *http.Request) {
		// Through the panel gate only the API is reached, never a page or /mcp.
		if fromGate(r) {
			switch {
			case s.PanelOn != nil && !s.PanelOn():
				writeError(w, r, domain.ErrForbidden.WithMessage(i18n.T("Přístup z domácí sítě je vypnutý.")))
			case strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/v1/work/") && canonical(r):
				serveMux(api, w, r)
			default:
				http.NotFound(w, r)
			}
			return
		}
		switch p := r.URL.Path; {
		case p == "/mcp":
			serveNamed(mcp, "/mcp", w, r)
		case strings.HasPrefix(p, "/v1/"):
			serveMux(api, w, r)
		case p == "/healthz" || p == "/readyz" || p == "/metrics":
			serveMux(ops, w, r)
		case strings.HasPrefix(p, "/static/"):
			serveNamed(static, "/static/", w, r)
		default:
			serveMux(web, w, r)
		}
	}))
}

// NewPublic serves the tunnel: an explicit allowlist and 404 for the rest.
func NewPublic(d Deps) http.Handler {
	s := newServer(d)
	oauth := s.webMux(false)
	mcp := s.mcpEndpoint()
	static := staticHandler()
	return s.wrap(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case !canonical(r):
			http.NotFound(w, r)
		case p == "/mcp":
			serveNamed(mcp, "/mcp", w, r)
		case p == "/static/style.css" || p == "/static/favicon.svg":
			serveNamed(static, "/static/", w, r)
		case isOAuthPath(p):
			serveMux(oauth, w, r)
		default:
			http.NotFound(w, r)
		}
	})
}

// NewWork serves the separate company realm.
func NewWork(d Deps) http.Handler {
	s := newServer(d)
	s.taskPath = "/v1/tasks/" // the management pages are not served here
	api := s.apiMux(s.workRoutes(), s.nodeRoutes())
	ops := s.mux(s.healthRoutes())
	web := s.webMux(true)
	mcp := s.mcpEndpoint()
	static := staticHandler()
	return s.wrap(s.checkHost(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case p == "/mcp":
			serveNamed(mcp, "/mcp", w, r)
		case strings.HasPrefix(p, "/v1/"):
			serveMux(api, w, r)
		case p == "/healthz" || p == "/readyz":
			serveMux(ops, w, r)
		case !canonical(r):
			http.NotFound(w, r)
		case p == "/static/style.css" || p == "/static/favicon.svg":
			serveNamed(static, "/static/", w, r)
		// Only the login pages of the management UI exist here.
		case isOAuthPath(p) || p == "/login" || p == "/logout" || strings.HasPrefix(p, "/invite/"):
			serveMux(web, w, r)
		// A login or an accepted invitation ends here.
		case p == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, i18n.T("Firemní část Family AI Hub. Webová správa tu není: připojte klienta MCP na adresu /mcp tohoto serveru.\n"))
		default:
			http.NotFound(w, r)
		}
	}))
}

// NewHealth is the loopback listener of processes whose main port must not
// expose health endpoints.
func NewHealth(ping func(context.Context) error, version string) http.Handler {
	s := newServer(Deps{Ping: ping, Version: version})
	return s.mux(s.healthRoutes())
}

// canonical rejects any spelling of a path that a proxy and the router could
// read differently: encoded characters, dot segments, double or trailing slashes.
func canonical(r *http.Request) bool {
	p := r.URL.Path
	return r.URL.RawPath == "" && strings.HasPrefix(p, "/") && path.Clean(p) == p
}

func isOAuthPath(p string) bool {
	return strings.HasPrefix(p, "/oauth/") || strings.HasPrefix(p, "/.well-known/oauth-") ||
		p == "/.well-known/openid-configuration"
}

func staticHandler() http.Handler {
	files := ui.Static()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	})
}
