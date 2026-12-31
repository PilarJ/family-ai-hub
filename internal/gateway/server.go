// Package gateway is the only part of the Hub that talks to foreign MCP servers.
// It has no database and keeps nothing on disk: every request names the server
// and carries the credential for that one request. Neither is ever logged.
package gateway

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/i18n"
	"familyhub/internal/netguard"
)

// Config sets up the gateway. Zero values take the defaults.
type Config struct {
	Key     string // shared with the api
	Version string

	// Resolver and Dial replace the network in tests.
	Resolver netguard.Resolver
	Dial     func(ctx context.Context, network, address string) (net.Conn, error)

	BreakerFailures int           // consecutive failures that open a circuit, 5
	BreakerCooldown time.Duration // 30 s
	QueueWait       time.Duration // how long a request waits for a free slot, 2 s
}

type gateway struct {
	cfg    Config
	limits *limits
}

// NewHandler serves the gateway endpoints of gwapi and GET /healthz.
func NewHandler(cfg Config) (http.Handler, error) {
	if cfg.Key == "" {
		return nil, errors.New(i18n.T("chybí klíč brány"))
	}
	if cfg.BreakerFailures == 0 {
		cfg.BreakerFailures = 5
	}
	if cfg.BreakerCooldown == 0 {
		cfg.BreakerCooldown = 30 * time.Second
	}
	if cfg.QueueWait == 0 {
		cfg.QueueWait = 2 * time.Second
	}
	g := &gateway{cfg: cfg, limits: newLimits(cfg)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	g.route(mux, gwapi.PathTools, "tools", handle(g.tools))
	g.route(mux, gwapi.PathCall, "call", handle(g.call))
	g.route(mux, gwapi.PathDiscover, "discover", handle(g.discover))
	g.route(mux, gwapi.PathRegister, "register", handle(g.register))
	g.route(mux, gwapi.PathExchange, "exchange", handle(g.exchange))
	g.route(mux, gwapi.PathRefresh, "refresh", handle(g.refresh))
	g.route(mux, gwapi.PathRevoke, "revoke", handle(g.revoke))
	return mux, nil
}

// operation is one endpoint: it returns the answer, the host it talked to and
// the failure.
type operation func(ctx context.Context, body []byte) (any, string, *gwapi.Error)

func handle[T any](f func(context.Context, T) (any, string, *gwapi.Error)) operation {
	return func(ctx context.Context, body []byte) (any, string, *gwapi.Error) {
		var in T
		d := json.NewDecoder(strings.NewReader(string(body)))
		d.DisallowUnknownFields()
		if d.Decode(&in) != nil {
			return nil, "", failure(gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent)
		}
		return f(ctx, in)
	}
}

func (g *gateway) route(mux *http.ServeMux, path, name string, run operation) {
	want := sha256.Sum256([]byte("Bearer " + g.cfg.Key))
	mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			writeError(w, failure(gwapi.CodeUnauthorized, gwapi.OutcomeNotSent))
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gwapi.MaxRequest))
		if err != nil {
			writeError(w, failure(gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent))
			return
		}
		start := time.Now()
		out, host, fail := run(r.Context(), body)
		code := "ok"
		if fail != nil {
			code = fail.Code
		}
		// The host only: a path or a query may hold a secret.
		slog.Info("gateway request", "op", name, "host", host, "result", code, "ms", time.Since(start).Milliseconds())
		if fail != nil {
			writeError(w, fail)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		e := json.NewEncoder(w)
		e.SetEscapeHTML(false)
		_ = e.Encode(out)
	})
}

var statuses = map[string]int{
	gwapi.CodeInvalidRequest: http.StatusBadRequest, gwapi.CodeUnauthorized: http.StatusUnauthorized,
	gwapi.CodeBlockedTarget: http.StatusUnprocessableEntity, gwapi.CodeInsecureTarget: http.StatusUnprocessableEntity,
	gwapi.CodeBusy: http.StatusServiceUnavailable, gwapi.CodeCircuitOpen: http.StatusServiceUnavailable,
	gwapi.CodeTimeout: http.StatusGatewayTimeout,
}

var messages = map[string]string{
	gwapi.CodeInvalidRequest: i18n.T("neplatný požadavek"),
	gwapi.CodeUnauthorized:   i18n.T("neplatný klíč brány"),
	gwapi.CodeBlockedTarget:  i18n.T("adresa serveru není povolená"),
	gwapi.CodeInsecureTarget: i18n.T("server musí používat HTTPS, místní adresu musí povolit vlastník"),
	gwapi.CodeAuthRequired:   i18n.T("server odmítl přihlášení"),
	gwapi.CodeForbidden:      i18n.T("server požadavek zakázal"),
	gwapi.CodeRedirect:       i18n.T("server přesměrovává jinam, zadejte cílovou adresu"),
	gwapi.CodeTimeout:        i18n.T("server neodpověděl včas"),
	gwapi.CodeUnreachable:    i18n.T("server není dostupný"),
	gwapi.CodeUpstream:       i18n.T("server odpověděl chybně"),
	gwapi.CodeTooLarge:       i18n.T("odpověď serveru je příliš velká"),
	gwapi.CodeRejected:       i18n.T("server volání odmítl"),
	gwapi.CodeNeedsInput:     i18n.T("nástroj vyžaduje doplňující dotazy, které Hub nepodporuje"),
	gwapi.CodeToolChanged:    i18n.T("nástroj se na serveru změnil"),
	gwapi.CodeBusy:           i18n.T("server právě zpracovává příliš mnoho požadavků"),
	gwapi.CodeCircuitOpen:    i18n.T("server opakovaně selhává, chvíli počkejte"),
	gwapi.CodeCanceled:       i18n.T("požadavek byl zrušen"),

	"resource_wider": i18n.T("server žádá přihlášení platné pro širší adresu, než jste zadali; povolit to musí vlastník"),

	"discovery_failed":    i18n.T("nepodařilo se zjistit, jak se k serveru přihlásit"),
	"resource_mismatch":   i18n.T("přihlašovací údaje serveru patří jiné adrese"),
	"issuer_mismatch":     i18n.T("přihlašovací server se představil jinou adresou"),
	"iss_mismatch":        i18n.T("odpověď přišla od jiného přihlašovacího serveru"),
	"no_pkce":             i18n.T("přihlašovací server nepodporuje PKCE"),
	"no_registration":     i18n.T("server neumí aplikaci zaregistrovat sám, zadejte údaje klienta"),
	"registration_failed": i18n.T("registrace aplikace se nezdařila"),
	"invalid_grant":       i18n.T("přihlášení vypršelo nebo bylo zrušeno, připojte účet znovu"),
	"invalid_client":      i18n.T("přihlašovací server nezná tuto aplikaci"),
	"revocation_failed":   i18n.T("odvolání přístupu se nezdařilo"),
}

func failure(code, outcome string) *gwapi.Error {
	m := messages[code]
	if m == "" {
		m = i18n.T("přihlášení k serveru se nezdařilo")
	}
	return &gwapi.Error{Code: code, Message: m, Outcome: outcome}
}

func writeError(w http.ResponseWriter, e *gwapi.Error) {
	status, ok := statuses[e.Code]
	if !ok {
		status = http.StatusBadGateway
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(gwapi.ErrorBody{Error: *e})
}

// destination is a validated gwapi.Target.
type destination struct {
	gwapi.Target
	url     *url.URL
	policy  *netguard.Policy
	timeout time.Duration
	key     string // of the limits
}

func (g *gateway) target(t gwapi.Target) (*destination, *gwapi.Error) {
	invalid := failure(gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent)
	u, err := netguard.ParseURL(t.URL)
	if err != nil || (t.Kind != gwapi.KindRemote && t.Kind != gwapi.KindApp) || len(t.ServerID) > 128 ||
		t.TimeoutSeconds < 0 || t.TimeoutSeconds > gwapi.MaxTimeout {
		return nil, invalid
	}
	private := t.AllowPrivate || t.Kind == gwapi.KindApp
	if u.Scheme == "http" && !private {
		return nil, failure(gwapi.CodeInsecureTarget, gwapi.OutcomeNotSent)
	}
	// The owner's exception covers exactly the host and port of this target.
	own := netguard.HostPort(u)
	policy := &netguard.Policy{
		Allow:    func(hostport string) bool { return private && hostport == own },
		Resolver: g.cfg.Resolver, Dial: g.cfg.Dial,
	}
	seconds := t.TimeoutSeconds
	if seconds == 0 {
		seconds = gwapi.DefaultTimeout
	}
	key := t.ServerID
	if key == "" {
		key = netguard.Origin(u) + u.Path
	}
	return &destination{Target: t, url: u, policy: policy, timeout: time.Duration(seconds) * time.Second, key: key}, nil
}
