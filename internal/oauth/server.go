// Package oauth is the OAuth 2.1 authorization server of the hub together with
// the browser login it needs (local password or an external OIDC issuer).
package oauth

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ui"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/time/rate"
)

//go:embed templates/*.html
var templates embed.FS

var (
	loginPage   = ui.Parse(templates, "templates/login.html")
	consentPage = ui.Parse(templates, "templates/consent.html")
	invitePage  = ui.Parse(templates, "templates/invite.html")
	errorPage   = ui.Parse(templates, "templates/error.html")
)

// DefaultRedirectHosts is used when Config.RedirectHosts is empty.
var DefaultRedirectHosts = []string{"claude.ai", "claude.com", "chatgpt.com", "my.home-assistant.io"}

type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	Name         string // shown on the login button
}

type Config struct {
	Pool     *pgxpool.Pool
	Identity *identity.Service
	// Audience is the listener this server runs on; credentials it issues are
	// accepted only there.
	Audience domain.Audience
	// BaseURL is the public origin of the listener and the OAuth issuer.
	BaseURL string
	// RedirectHosts are the HTTPS hosts dynamic and metadata-document clients
	// may redirect to. Loopback is always allowed.
	RedirectHosts []string
	OIDC          *OIDCConfig
	SecureCookies bool
	// WorkRealm names the cookies differently. Cookies ignore the port, so the
	// family and work listeners of one host would otherwise overwrite each other.
	WorkRealm bool
	Demo      bool
}

type Server struct {
	cfg  Config
	base string

	loginLimit, registerLimit, tokenLimit *ipLimiter

	// SSRF guard and TLS settings of the client metadata fetch; tests replace them.
	allowIP func(netip.Addr) bool
	cimdTLS *tls.Config

	oidcMu       sync.Mutex
	oidcProvider *oidc.Provider
}

func New(cfg Config) (*Server, error) {
	if cfg.Pool == nil || cfg.Identity == nil {
		return nil, errors.New(i18n.T("oauth: chybí databáze nebo služba identit"))
	}
	if cfg.Audience != domain.AudiencePrivate && cfg.Audience != domain.AudiencePublic {
		return nil, errors.New(i18n.T("oauth: neznámé publikum"))
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return nil, errors.New(i18n.T("oauth: základní adresa musí být http(s)://host[:port] bez cesty"))
	}
	if len(cfg.RedirectHosts) == 0 {
		cfg.RedirectHosts = DefaultRedirectHosts
	}
	cfg.RedirectHosts = slices.Clone(cfg.RedirectHosts)
	for i, h := range cfg.RedirectHosts {
		cfg.RedirectHosts[i] = strings.ToLower(h)
	}
	if cfg.OIDC != nil && (cfg.OIDC.Issuer == "" || cfg.OIDC.ClientID == "") {
		return nil, errors.New(i18n.T("oauth: externí vydavatel potřebuje issuer a client ID"))
	}
	return &Server{
		cfg: cfg, base: base,
		loginLimit:    newIPLimiter(rate.Every(6*time.Second), 10),
		registerLimit: newIPLimiter(rate.Every(30*time.Second), 10),
		tokenLimit:    newIPLimiter(rate.Every(time.Second), 30),
		allowIP:       publicIP,
	}, nil
}

// ResourceMetadataURL belongs into the WWW-Authenticate header of /mcp.
func (s *Server) ResourceMetadataURL() string {
	return s.base + "/.well-known/oauth-protected-resource/mcp"
}

func (s *Server) resource() string { return s.base + "/mcp" }

// Routes registers /.well-known/* and /oauth/*.
func (s *Server) Routes(mux *http.ServeMux) {
	cop := http.NewCrossOriginProtection()
	form := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, cop.Handler(h)) }

	// Endpoints a browser-based client calls from its own origin. They take no
	// cookies, so a wildcard origin grants nothing.
	open := func(method, path string, h http.HandlerFunc) {
		mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			h(w, r)
		})
		mux.HandleFunc("OPTIONS "+path, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", method)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Protocol-Version")
			w.Header().Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
		})
	}

	open("GET", "/.well-known/oauth-protected-resource", s.resourceMetadata)
	open("GET", "/.well-known/oauth-protected-resource/mcp", s.resourceMetadata)
	open("GET", "/.well-known/oauth-authorization-server", s.serverMetadata)
	open("GET", "/.well-known/openid-configuration", s.serverMetadata)
	open("POST", "/oauth/register", s.register)
	open("POST", "/oauth/token", s.token)
	open("POST", "/oauth/revoke", s.revoke)

	mux.HandleFunc("GET /oauth/authorize", s.authorizeForm)
	form("POST /oauth/authorize", s.authorizeDecision)
	mux.HandleFunc("GET /oauth/login", s.loginForm)
	form("POST /oauth/login", s.loginSubmit)
	mux.HandleFunc("GET /oauth/oidc/start", s.oidcStart)
	mux.HandleFunc("GET /oauth/oidc/invite/{token}", s.oidcInviteForm)
	form("POST /oauth/oidc/invite/{token}", s.oidcInviteStart)
	mux.HandleFunc("GET /oauth/oidc/callback", s.oidcCallback)
}

// ---- session cookie ----

const sessionCookie = "session"

// cookieName is "hub_session" or "hub_work_session" and the like. With secure
// cookies the __Host- prefix stops other subdomains from planting one.
func (s *Server) cookieName(kind string) string {
	name := "hub_" + kind
	if s.cfg.WorkRealm {
		name = "hub_work_" + kind
	}
	if s.cfg.SecureCookies {
		name = "__Host-" + name
	}
	return name
}

// SessionToken returns the session cookie value, or "". Only the one name of
// this listener is read, never a fallback without the prefix.
func (s *Server) SessionToken(r *http.Request) string {
	c, err := r.Cookie(s.cookieName(sessionCookie))
	if err != nil {
		return ""
	}
	return c.Value
}

func (s *Server) setCookie(w http.ResponseWriter, kind, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: s.cookieName(kind), Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.cfg.SecureCookies, SameSite: http.SameSiteLaxMode,
	})
}

// SetSession and ClearSession take secure to fit web.Config; the server's own
// SecureCookies decides, so that reading and writing can never disagree.
func (s *Server) SetSession(w http.ResponseWriter, token string, _ bool) {
	s.setCookie(w, sessionCookie, token, int(identity.SessionTTL.Seconds()))
}

func (s *Server) ClearSession(w http.ResponseWriter, _ bool) { s.setCookie(w, sessionCookie, "", -1) }

// session returns the logged-in browser user, or nil.
func (s *Server) session(r *http.Request) (*domain.Identity, error) {
	id, err := s.cfg.Identity.Authenticate(r.Context(), s.SessionToken(r), s.cfg.Audience)
	if errors.Is(err, domain.ErrUnauthorized) {
		return nil, nil
	}
	if err != nil || id.ConnectionKind != domain.ConnSession {
		return nil, err
	}
	return id, nil
}

// startSession replaces whatever session the browser had with the new one.
func (s *Server) startSession(ctx context.Context, w http.ResponseWriter, r *http.Request, token string) {
	if old := s.SessionToken(r); old != "" {
		if err := s.cfg.Identity.Logout(ctx, old); err != nil {
			slog.WarnContext(ctx, "old session not revoked", "err", err)
		}
	}
	s.SetSession(w, token, s.cfg.SecureCookies)
}

// ---- responses ----

// sameOriginReferrer keeps the Origin header on form posts. With the stricter
// "no-referrer" browsers send "Origin: null", which fails the cross-origin
// check on plain HTTP addresses where Sec-Fetch-Site is absent.
type sameOriginReferrer struct{ http.ResponseWriter }

func (w sameOriginReferrer) WriteHeader(code int) {
	w.Header().Set("Referrer-Policy", "same-origin")
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) render(w http.ResponseWriter, t *template.Template, status int, p ui.Page) {
	p.Demo = s.cfg.Demo
	ui.Render(sameOriginReferrer{w}, t, status, p)
}

// fail shows an error page; unexpected errors are logged, not displayed.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	e := domain.AsError(err)
	if e == domain.ErrInternal {
		slog.ErrorContext(r.Context(), "oauth request failed", "route", r.Pattern, "err", err, "correlation_id", domain.CorrelationFrom(r.Context()))
	}
	s.render(w, errorPage, e.Status, ui.Page{Title: i18n.T("Nelze pokračovat"), Error: e.Message})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func oauthError(w http.ResponseWriter, status int, code, description string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func internalError(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "oauth request failed", "route", r.Pattern, "err", err, "correlation_id", domain.CorrelationFrom(r.Context()))
	oauthError(w, http.StatusInternalServerError, "server_error", "unexpected error")
}

// ---- rate limiting ----

const maxTrackedIPs = 4096

type ipLimiter struct {
	mu    sync.Mutex
	every rate.Limit
	burst int
	ips   map[string]*rate.Limiter
}

func newIPLimiter(every rate.Limit, burst int) *ipLimiter {
	return &ipLimiter{every: every, burst: burst, ips: map[string]*rate.Limiter{}}
}

func (l *ipLimiter) allow(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	lim := l.ips[ip]
	if lim == nil {
		if len(l.ips) >= maxTrackedIPs {
			clear(l.ips) // bounded memory matters more than precision here
		}
		lim = rate.NewLimiter(l.every, l.burst)
		l.ips[ip] = lim
	}
	return lim.Allow()
}

// clientIP trusts CF-Connecting-IP only on the public listener, which is
// reachable solely through the tunnel.
func (s *Server) clientIP(r *http.Request) string {
	if s.cfg.Audience == domain.AudiencePublic {
		if ip, err := netip.ParseAddr(r.Header.Get("CF-Connecting-IP")); err == nil {
			return ip.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
