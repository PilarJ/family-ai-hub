package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"familyhub/internal/calendar/calsync"
	"familyhub/internal/config"
	"familyhub/internal/connect"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/httpapi"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/mcpapi"
	"familyhub/internal/memory"
	"familyhub/internal/modules"
	"familyhub/internal/notify"
	"familyhub/internal/oauth"
	"familyhub/internal/ops"
	"familyhub/internal/settings"
	"familyhub/internal/tasks"
	"familyhub/internal/ui"
	"familyhub/internal/web"
	"familyhub/internal/work"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	listenerPrivate = "private"
	listenerPublic  = "public"
	listenerWork    = "work"

	sweepInterval = 5 * time.Second
	drainTimeout  = 20 * time.Second
)

// Variables only so that tests need not wait for real time.
var (
	// How late a reminder can be on a healthy Hub.
	noticeInterval = 5 * time.Second
	familyClock    func() time.Time // nil = the real one
)

// publicHealthAddr is where the public listener answers health checks; a
// variable only so that tests can take a free port.
var publicHealthAddr = "127.0.0.1:8091"

func init() {
	commands["serve"] = command{i18n.T("spustí HTTP rozhraní (--listener private|public|work)"), runServe}
	commands["mcp-schema"] = command{i18n.T("vypíše schémata MCP nástrojů jako JSON"), func(context.Context, []string) error {
		out, err := mcpapi.Schemas(modules.Catalog)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(out)
		return err
	}}
	commands["openapi"] = command{i18n.T("vypíše popis REST rozhraní rodinných modulů jako JSON"), func(context.Context, []string) error {
		out, err := ops.OpenAPI(modules.Catalog, "1")
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(out)
		return err
	}}
}

type serveConfig struct {
	listener, listen, baseURL   string
	linkBase                    string // where notifications would link: the private pages
	databaseURL                 string
	maxConns                    int
	secretKey                   []byte
	filesKey                    []byte // private listener only
	tlsCert, tlsKey             string
	timezone                    string
	demo                        bool
	oidc                        *oauth.OIDCConfig
	redirectHosts               []string
	metricsToken                string
	settingsDir, tunnelStatus   string
	panelCert                   string // public part of the panel gate's certificate
	publicStatus                string
	adapterURL, adapterKey      string
	gatewayURL, gatewayKey      string
	homeRefresh                 time.Duration
	audience                    domain.Audience
	secureCookies, sweepEnabled bool
	// senders: the background work that reaches out of the Hub.
	senders bool
}

func loadServeConfig(listener string) (serveConfig, error) {
	var l config.Loader
	c := serveConfig{listener: listener, audience: domain.AudiencePrivate}
	listen, filesKey := ":8080", ""
	switch listener {
	case listenerPrivate:
		c.sweepEnabled = true
		c.metricsToken = l.String("HUB_METRICS_TOKEN", "")
		filesKey = l.String("HUB_FILES_KEY", "")
		c.settingsDir = l.String("HUB_SETTINGS_DIR", "")
		c.tunnelStatus = l.String("HUB_TUNNEL_STATUS_FILE", "")
		c.panelCert = l.String("HUB_PANEL_CERT_FILE", "")
		c.publicStatus = l.String("HUB_PUBLIC_STATUS_FILE", "")
		c.adapterURL = l.String("HUB_ADAPTER_URL", "")
		c.adapterKey = l.String("HUB_ADAPTER_KEY", "")
		// Off while ./hub only verifies a restore, update or trial.
		c.senders = l.Bool("HUB_SENDERS", true)
	case listenerPublic:
		c.audience, listen = domain.AudiencePublic, ":8081"
		// No adapter settings: this process must not reach Home Assistant. The
		// public address comes from the settings and is always https.
		c.settingsDir, c.secureCookies = l.Required("HUB_SETTINGS_DIR"), true
		c.publicStatus = l.String("HUB_PUBLIC_STATUS_FILE", "")
	case listenerWork:
		listen = ":8082"
		c.sweepEnabled = true
		c.adapterURL = l.Required("HUB_ADAPTER_URL")
		c.adapterKey = l.Required("HUB_ADAPTER_KEY")
	default:
		return c, fmt.Errorf(i18n.T("neznámý listener %q: zvolte private, public nebo work"), listener)
	}
	if listener != listenerWork {
		c.gatewayURL = l.String("HUB_GATEWAY_URL", "")
		c.gatewayKey = l.String("HUB_GATEWAY_KEY", "")
	}
	c.listen = l.String("HUB_LISTEN", listen)
	if listener != listenerPublic {
		c.baseURL = strings.TrimRight(l.Required("HUB_BASE_URL"), "/")
		c.secureCookies = strings.HasPrefix(c.baseURL, "https://")
		c.linkBase = c.baseURL
	} else {
		// Only to tell what a phone's link can reach; nothing is served on it.
		c.linkBase = strings.TrimRight(l.String("HUB_BASE_URL", ""), "/")
	}
	c.databaseURL = db.WithPassword(l.Required("HUB_DATABASE_URL"), l.String("HUB_APP_DB_PASSWORD", ""))
	c.maxConns = l.Int("HUB_DB_MAX_CONNS", 10)
	key := l.Required("HUB_SECRET_KEY")
	// The variables below hold paths, not secret contents.
	c.tlsCert, c.tlsKey = l.String("HUB_TLS_CERT_FILE", ""), l.String("HUB_TLS_KEY_FILE", "")
	c.timezone = l.String("HUB_TIMEZONE", "Europe/Prague")
	c.demo = l.Bool("HUB_DEMO", false)
	refresh := l.String("HUB_HOME_REFRESH", home.DefaultRefreshInterval.String())
	c.redirectHosts = l.List("HUB_OAUTH_REDIRECT_HOSTS")
	if issuer := l.String("HUB_OIDC_ISSUER", ""); issuer != "" {
		c.oidc = &oauth.OIDCConfig{Issuer: issuer, ClientID: l.Required("HUB_OIDC_CLIENT_ID"),
			ClientSecret: l.String("HUB_OIDC_CLIENT_SECRET", ""), Name: l.String("HUB_OIDC_NAME", "")}
	}
	if err := l.Err(); err != nil {
		return c, err
	}
	var err error
	if c.homeRefresh, err = time.ParseDuration(refresh); err != nil || c.homeRefresh < 5*time.Second || c.homeRefresh > time.Hour {
		return c, errors.New(i18n.T("HUB_HOME_REFRESH musí být doba od 5s do 1h"))
	}
	if c.secretKey, err = base64.StdEncoding.DecodeString(key); err != nil || len(c.secretKey) != 32 {
		return c, errors.New(i18n.T("HUB_SECRET_KEY musí být 32 bajtů v base64"))
	}
	if filesKey != "" {
		if c.filesKey, err = base64.StdEncoding.DecodeString(filesKey); err != nil || len(c.filesKey) != 32 {
			return c, errors.New(i18n.T("HUB_FILES_KEY musí být 32 bajtů v base64"))
		}
	}
	if (c.tlsCert == "") != (c.tlsKey == "") {
		return c, errors.New(i18n.T("HUB_TLS_CERT_FILE a HUB_TLS_KEY_FILE nastavte společně"))
	}
	if (c.gatewayURL == "") != (c.gatewayKey == "") {
		return c, errors.New(i18n.T("HUB_GATEWAY_URL a HUB_GATEWAY_KEY nastavte společně"))
	}
	if c.maxConns < 1 {
		return c, errors.New(i18n.T("HUB_DB_MAX_CONNS musí být alespoň 1"))
	}
	return c, nil
}

func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listener := fs.String("listener", listenerPrivate, i18n.T("private, public nebo work"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadServeConfig(*listener)
	if err != nil {
		return err
	}
	location, err := time.LoadLocation(cfg.timezone)
	if err != nil {
		return fmt.Errorf("HUB_TIMEZONE: %w", err)
	}
	if err := ui.SetTimezone(cfg.timezone); err != nil {
		return err
	}

	pool, err := db.Open(ctx, cfg.databaseURL, cfg.maxConns)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.CheckSchema(ctx, pool); err != nil {
		return err
	}

	accounts := identity.New(pool)
	newAS := func(audience domain.Audience, baseURL string, secure bool) (*oauth.Server, error) {
		return oauth.New(oauth.Config{Pool: pool, Identity: accounts, Audience: audience, BaseURL: baseURL,
			RedirectHosts: cfg.redirectHosts, OIDC: cfg.oidc, SecureCookies: secure, Demo: cfg.demo,
			WorkRealm: cfg.listener == listenerWork})
	}
	memories := memory.New(pool)
	queue := tasks.New(tasks.Config{Pool: pool, SecretKey: cfg.secretKey, Demo: cfg.demo,
		WorkRealm: cfg.listener == listenerWork})

	deps := httpapi.Deps{
		Auth: accounts, Memories: memories, Tasks: queue, Work: queue,
		BaseURL: cfg.baseURL, Audience: cfg.audience, MetricsToken: cfg.metricsToken,
		Ping:         func(ctx context.Context) error { return db.CheckSchema(ctx, pool) },
		ExtraMetrics: httpapi.DBMetrics(pool), Location: location, Demo: cfg.demo, Version: Version,
	}
	tools := mcpapi.Config{Version: Version, Memories: memories, Tasks: queue, Demo: cfg.demo, Location: location}
	webConfig := web.Config{Accounts: accounts, Sessions: accounts, Memories: memories, Tasks: queue, Nodes: queue,
		Pool: pool, SecureCookies: cfg.secureCookies, Demo: cfg.demo, Version: Version,
		BaseURL: cfg.baseURL, CertFile: cfg.tlsCert}
	var foreign *connect.Service
	// publicHandler is what the public listener serves under an address; the
	// private one builds it too, to check it before remote access is enabled.
	publicHandler := func(publicURL string) (http.Handler, error) {
		as, err := newAS(domain.AudiencePublic, publicURL, true)
		if err != nil {
			return nil, err
		}
		d := deps
		d.OAuthRoutes, d.UIRoutes, d.BaseURL, d.Audience = withClientMetadata(foreign, as.Routes), nil, publicURL, domain.AudiencePublic
		return httpapi.NewPublic(d), nil
	}

	var homeLoop func(context.Context, time.Duration)
	var answerChecks func(context.Context)       // public listener only
	var remote *settings.Cached[settings.Tunnel] // public listener only
	var publicURL func() string
	var phones ops.Pusher                        // private listener only
	var reminders *notify.Worker                 // private listener only
	var calendars *calsync.Service               // private listener only
	var parts func(context.Context) domain.Parts // nil means all
	if cfg.listener == listenerWork {
		invoices, err := work.NewHTTPClient(cfg.adapterURL, cfg.adapterKey)
		if err != nil {
			return err
		}
		deps.WorkInvoices, tools.WorkInvoices = invoices, invoices
	} else {
		dir := settings.Dir(cfg.settingsDir)
		serviceConfig := home.ServiceConfig{Pool: pool, AdapterURL: cfg.adapterURL, AdapterKey: cfg.adapterKey,
			Demo: cfg.demo, CacheMaxAge: home.CacheMaxAge(cfg.homeRefresh)}
		if cfg.settingsDir != "" {
			entities := settings.NewCached("entities", settings.PollInterval, dir.Entities)
			serviceConfig.Live = entities.Get
		}
		if cfg.listener == listenerPublic {
			remote = settings.NewCached("tunnel", settings.PollInterval, dir.Tunnel)
			// Nothing is refreshed for readers that cannot come.
			serviceConfig.Announce = func() bool { return !cfg.demo && remote.Get().Enabled }
			if !cfg.demo && cfg.publicStatus != "" {
				answerChecks = func(ctx context.Context) {
					answerPublicChecks(ctx, dir, cfg.publicStatus, time.Second, func(ctx context.Context, publicURL string) error {
						h, err := publicHandler(publicURL)
						if err != nil {
							return err
						}
						if err := checkPublic(ctx, h, publicURL); err != nil {
							return err
						}
						return deps.Ping(ctx)
					})
				}
			}
		}
		// Without an adapter the service answers from the values the private
		// process stores while a public one announces itself.
		house := home.NewService(serviceConfig)
		if cfg.listener == listenerPublic {
			homeLoop = house.RunRemoteHeartbeat
		} else {
			homeLoop = house.RunRefresh
			if !cfg.demo && cfg.adapterURL != "" {
				phones = house
			}
			// Changes of logins and rights ask for these, settings or not.
			webConfig.VerifyPassword = func(ctx context.Context, id *domain.Identity, password string) error {
				return accounts.VerifyPassword(ctx, id, password, domain.AudiencePrivate)
			}
			webConfig.ChangePassword = func(ctx context.Context, id *domain.Identity, old, next string) error {
				return accounts.ChangePassword(ctx, id, old, next, domain.AudiencePrivate)
			}
			webConfig.ExternalSignIn = accounts.ExternalSignIn
			if cfg.settingsDir != "" {
				webConfig.Settings, webConfig.HomeAdmin, webConfig.BaseURL = dir, house, cfg.baseURL
				webConfig.TunnelStatusFile = cfg.tunnelStatus
				webConfig.PanelCertFile = cfg.panelCert
				deps.PanelOn = dir.PanelOn
				webConfig.CheckPublic = confirmPublic(dir, cfg.publicStatus)
			}
		}
		deps.Home, tools.Home, webConfig.Home = house, house, house
		if cfg.settingsDir != "" {
			tunnel := settings.NewCached("public address", settings.PollInterval, dir.Tunnel)
			publicURL = func() string {
				if t := tunnel.Get(); t.Enabled && !cfg.demo {
					return t.PublicURL
				}
				return ""
			}
			every := time.Duration(0) // a choice made here shows at once
			if cfg.listener == listenerPublic {
				every = settings.PollInterval
			}
			var connected func(context.Context) (bool, error)
			if cfg.listener == listenerPrivate && cfg.adapterURL != "" {
				connected = func(ctx context.Context) (bool, error) {
					c, err := house.Connection(ctx)
					return c.Connected, err
				}
			}
			on := partsSource(dir, pool, cfg.demo, every, connected)
			parts = on
			gated := partTasks{Tasks: queue, parts: on}
			gatedHome := partHome{Home: house, parts: on}
			deps.Tasks, tools.Tasks, webConfig.Tasks = gated, gated, gated
			deps.Home, tools.Home, webConfig.Home = gatedHome, gatedHome, gatedHome
			deps.Parts, webConfig.Parts = func() domain.Parts { return on(context.Background()) }, on
			tools.Parts = deps.Parts
		}
	}
	if cfg.listener != listenerWork {
		family := ops.NewRunner(&ops.Env{Pool: pool, Location: location, Home: deps.Home, FilesKey: cfg.filesKey,
			BaseURL: cfg.linkBase, Demo: cfg.demo, Clock: familyClock}, modules.Catalog)
		if cfg.listener == listenerPrivate {
			family.Env.Push = phones
			reminders = &notify.Worker{Runner: family}
			calendars = &calsync.Service{Runner: family} // needs the key only this listener has
		}
		deps.Modules, tools.Modules, webConfig.Modules = family, family, family
	}
	foreign, err = connectServers(ctx, cfg, pool, publicURL, parts, &deps, &tools)
	if err != nil {
		return err
	}
	// The interface stays nil without a gateway: the pages are then not there.
	if foreign != nil {
		webConfig.MCP, webConfig.BaseURL = foreign, cfg.baseURL
	}
	deps.MCP = mcpapi.New(tools)
	var handler http.Handler
	if cfg.listener == listenerPublic {
		p := &publicSwitch{build: publicHandler, tunnel: func() settings.Tunnel {
			if cfg.demo {
				return settings.Tunnel{}
			}
			return remote.Get()
		}}
		handler = p
	} else {
		as, err := newAS(cfg.audience, cfg.baseURL, cfg.secureCookies)
		if err != nil {
			return err
		}
		webConfig.SessionToken, webConfig.SetSession, webConfig.ClearSession = as.SessionToken, as.SetSession, as.ClearSession
		if cfg.oidc != nil {
			webConfig.OIDCInviteURL = as.OIDCInviteURL
		}
		deps.OAuthRoutes, deps.UIRoutes = as.Routes, web.New(webConfig).Routes
		if cfg.listener == listenerWork {
			handler = httpapi.NewWork(deps)
		} else {
			handler = httpapi.NewPrivate(deps)
		}
	}

	servers := []*http.Server{newHTTPServer(cfg.listen, handler)}
	if cfg.listener == listenerPublic {
		servers = append(servers, newHTTPServer(publicHealthAddr, httpapi.NewHealth(deps.Ping, Version)))
	}

	var background sync.WaitGroup
	sweepCtx, stopSweep := context.WithCancel(ctx)
	defer func() { stopSweep(); background.Wait() }() // runs before pool.Close
	if cfg.sweepEnabled {
		background.Go(func() { sweepLoop(sweepCtx, queue) })
	}
	if cfg.sweepEnabled && cfg.senders {
		background.Go(func() {
			if !awaitConfirmed(sweepCtx, pool) {
				return
			}
			// It revokes tokens at the services of others.
			if foreign != nil {
				background.Go(func() { connectSweep(sweepCtx, foreign) })
			}
			if reminders != nil {
				background.Go(func() { reminders.Loop(sweepCtx, noticeInterval) })
				background.Go(func() { calendars.Loop(sweepCtx, noticeInterval) })
			}
		})
	}
	if homeLoop != nil {
		background.Go(func() { homeLoop(sweepCtx, cfg.homeRefresh) })
	}
	if answerChecks != nil {
		background.Go(func() { answerChecks(sweepCtx) })
	}
	slog.Info("serving", "listener", cfg.listener, "addr", cfg.listen, "tls", cfg.tlsCert != "", "demo", cfg.demo, "version", Version)
	return serveAll(ctx, servers, cfg.tlsCert, cfg.tlsKey)
}

// awaitConfirmed waits until the data may be acted upon outside the Hub. From
// before an update or restore until it is confirmed, ./hub of every release,
// 1.2.0 included, keeps the previous database as "<name>_prev"; until then
// everything may still be thrown away, and a message cannot be taken back.
// False: ctx ended first.
func awaitConfirmed(ctx context.Context, pool *pgxpool.Pool) bool {
	for logged := false; ; {
		var pending bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = current_database() || '_prev')`).Scan(&pending)
		if err == nil && !pending {
			return true
		}
		if err == nil && !logged {
			slog.Info("nothing is sent until the update or restore is confirmed")
			logged = true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(noticeInterval):
		}
	}
}

func sweepLoop(ctx context.Context, queue domain.WorkQueue) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		if err := queue.Sweep(ctx); err != nil && ctx.Err() == nil {
			mcpapi.PublicError(ctx, "sweep", err) // logs without row values
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr: addr, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       time.Minute,
		WriteTimeout:      150 * time.Second, // above the longest request timeout
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    32 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
}

// serveAll runs the servers until ctx ends, then stops accepting and drains.
// TLS applies to the first server; the health listener stays on plain loopback.
func serveAll(ctx context.Context, servers []*http.Server, cert, key string) error {
	listeners := make([]net.Listener, len(servers))
	for i, srv := range servers {
		l, err := net.Listen("tcp", srv.Addr)
		if err != nil {
			return err
		}
		defer l.Close()
		listeners[i] = l
	}
	failed := make(chan error, len(servers))
	for i, srv := range servers {
		go func() {
			var err error
			if i == 0 && cert != "" {
				err = srv.ServeTLS(listeners[i], cert, key)
			} else {
				err = srv.Serve(listeners[i])
			}
			if !errors.Is(err, http.ErrServerClosed) {
				failed <- err
			}
		}()
	}

	var result error
	select {
	case <-ctx.Done():
		slog.Info("shutting down")
	case result = <-failed:
	}
	drain, cancel := context.WithTimeout(context.Background(), drainTimeout)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(drain); err != nil {
			_ = srv.Close()
		}
	}
	return result
}
