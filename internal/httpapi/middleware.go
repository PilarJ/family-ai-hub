package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/mcpapi"
)

const (
	requestTimeout  = 30 * time.Second
	transferTimeout = 2 * time.Minute // export and attachments
)

// requestInfo collects what the access log needs from deeper layers.
type requestInfo struct{ route, principal string }

type infoKey struct{}

func info(ctx context.Context) *requestInfo {
	if i, ok := ctx.Value(infoKey{}).(*requestInfo); ok {
		return i
	}
	return &requestInfo{}
}

func serveMux(mux *http.ServeMux, w http.ResponseWriter, r *http.Request) {
	// ServeMux records the matched pattern on this very request.
	defer func() {
		if r.Pattern != "" {
			info(r.Context()).route = r.Pattern
		}
	}()
	mux.ServeHTTP(w, r)
}

func serveNamed(h http.Handler, route string, w http.ResponseWriter, r *http.Request) {
	info(r.Context()).route = route
	h.ServeHTTP(w, r)
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (w *recorder) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// wrap adds everything that applies to every request. The log line never holds
// the path, query, body or credentials: only the route pattern.
func (s *server) wrap(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		in := &requestInfo{}
		correlation := newCorrelationID()
		timeout := requestTimeout
		// /mcp: a call of another server may take up to its own limit; the Hub's
		// tools keep the short one inside mcpapi.
		if r.URL.Path == "/v1/export" || r.URL.Path == "/mcp" || strings.Contains(r.URL.Path, "/attachments") ||
			strings.HasPrefix(r.URL.Path, "/v1/files/") || strings.HasPrefix(r.URL.Path, "/v1/records/") && strings.HasSuffix(r.URL.Path, "/files") {
			timeout = transferTimeout
		}
		ctx, cancel := context.WithTimeout(context.WithValue(r.Context(), infoKey{}, in), timeout)
		defer cancel()
		r = r.WithContext(domain.WithCorrelation(ctx, correlation))
		rec := &recorder{ResponseWriter: w}

		h := rec.Header()
		h.Set("X-Correlation-ID", correlation)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		// same-origin, not no-referrer: otherwise browsers on plain http send
		// "Origin: null" with forms and the CSRF check refuses them.
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		// Pages rendered by ui replace this with their own policy.
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		if s.base.Scheme == "https" {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}

		defer func() {
			p := recover()
			if p != nil && p != http.ErrAbortHandler {
				// The panic value may quote user data; the stack does not.
				slog.ErrorContext(r.Context(), "panic", "correlation_id", correlation, "stack", string(debug.Stack()))
				if rec.status == 0 {
					writeError(rec, r, domain.ErrInternal)
				}
			}
			status, route := rec.status, in.route
			if status == 0 {
				status = http.StatusOK
			}
			if route == "" {
				route = "unmatched"
			}
			took := time.Since(start)
			s.metrics.observe(route, status, took)
			slog.InfoContext(r.Context(), "request", "method", r.Method, "route", route, "status", status,
				"ms", took.Milliseconds(), "principal", in.principal, "correlation_id", correlation)
			if p == http.ErrAbortHandler {
				panic(p) // tell net/http to drop the unfinished response
			}
		}()

		// Health and metrics stay reachable when the server is saturated.
		if p := r.URL.Path; p != "/healthz" && p != "/readyz" && p != "/metrics" {
			select {
			case s.slots <- struct{}{}:
				defer func() { <-s.slots }()
			default:
				rec.Header().Set("Retry-After", "1")
				writeError(rec, r, domain.ErrUnavailable.WithMessage(i18n.T("Server je přetížený, zkuste to za chvíli.")))
				return
			}
		}
		next(rec, r)
	})
}

func newCorrelationID() string {
	var b [12]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// checkHost stops DNS rebinding on listeners reachable from a browser at home.
// Besides the base URL and loopback it accepts single-label names (Compose
// service aliases such as "api"), which cannot be registered in public DNS.
func (s *server) checkHost(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.hostAllowed(r.Host) {
			writeError(w, r, &domain.Error{Code: domain.ErrForbidden.Code, Status: http.StatusMisdirectedRequest,
				Message: i18n.T("Server na této adrese neobsluhuje. Použijte nastavenou adresu Hubu.")})
			return
		}
		next(w, r)
	}
}

func (s *server) hostAllowed(host string) bool {
	if strings.EqualFold(host, s.base.Host) {
		return true
	}
	name := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		name = h
	}
	name = strings.Trim(name, "[]")
	if isLoopback(name) || (s.base.Port() == "" && strings.EqualFold(name, s.base.Hostname())) {
		return true
	}
	return name != "" && !strings.ContainsAny(name, ".:")
}

func isLoopback(name string) bool {
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}

// originAllowed applies to /mcp: native clients send no Origin, a browser page
// on another site must not reach the tools.
func (s *server) originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Scheme, s.base.Scheme) && strings.EqualFold(u.Host, s.base.Host) {
		return true
	}
	return s.Audience != domain.AudiencePublic && isLoopback(u.Hostname())
}

func bearer(r *http.Request) string {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

// fromGate: the request carries the mark of the panel gate, whatever its value.
func fromGate(r *http.Request) bool {
	_, ok := r.Header[domain.PanelGateHeader]
	return ok
}

// authenticate verifies the bearer on every request; cookies are ignored here,
// which also rules out CSRF against the API.
func (s *server) authenticate(r *http.Request) (*http.Request, *domain.Identity, error) {
	token := bearer(r)
	if token == "" {
		return r, nil, domain.ErrUnauthorized
	}
	id, err := s.Auth.Authenticate(r.Context(), token, s.Audience)
	if err != nil {
		return r, nil, err
	}
	info(r.Context()).principal = id.Principal.ID
	// 401, so that the integration asks for another token.
	if fromGate(r) && (id.Principal.Profile != domain.ProfilePanel || id.ConnectionKind != domain.ConnPAT) {
		return r, nil, domain.ErrUnauthorized.WithMessage(i18n.T("Přes bránu panelu se přihlásí jen token účtu panelu."))
	}
	return r.WithContext(domain.WithIdentity(r.Context(), id)), id, nil
}

func (s *server) mcpEndpoint() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.originAllowed(r.Header.Get("Origin")) {
			writeError(w, r, domain.ErrForbidden.WithMessage(i18n.T("Požadavek z této webové stránky není povolen.")))
			return
		}
		r, id, err := s.authenticate(r)
		// The browser session belongs to the web UI and REST; tools are only for
		// connected clients, which can be listed and revoked one by one.
		if err == nil && id.ConnectionKind != domain.ConnOAuth && id.ConnectionKind != domain.ConnPAT {
			err = domain.ErrUnauthorized
		}
		if err != nil {
			if domain.AsError(err).Status == http.StatusUnauthorized {
				challenge := `Bearer resource_metadata="` + s.BaseURL + `/.well-known/oauth-protected-resource/mcp"`
				if bearer(r) != "" {
					challenge += `, error="invalid_token"`
				}
				w.Header().Set("WWW-Authenticate", challenge)
			}
			writeError(w, r, err)
			return
		}
		if s.MCP == nil {
			http.NotFound(w, r)
			return
		}
		s.MCP.ServeHTTP(w, r.WithContext(mcpapi.WithTaskPath(r.Context(), s.taskPath)))
	})
}
