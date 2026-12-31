package main

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"

	"familyhub/internal/domain"
	"familyhub/internal/identity"
	"github.com/jackc/pgx/v5"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestLoadServeConfig(t *testing.T) {
	set := func(extra map[string]string) {
		for name, value := range map[string]string{
			"HUB_BASE_URL": "http://127.0.0.1:8480", "HUB_PUBLIC_URL": "https://ai.example.test",
			"HUB_DATABASE_URL": "postgres://hub_app@db/hub", "HUB_APP_DB_PASSWORD": "pw",
			"HUB_SECRET_KEY":    "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
			"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_LISTEN": "", "HUB_DB_MAX_CONNS": "",
			"HUB_SETTINGS_DIR": "/settings",
		} {
			t.Setenv(name, value)
		}
		for name, value := range extra {
			t.Setenv(name, value)
		}
	}
	set(nil)
	c, err := loadServeConfig("public")
	if err != nil || c.audience != domain.AudiencePublic || c.listen != ":8081" || !c.secureCookies || c.sweepEnabled {
		t.Fatalf("public: %+v %v", c.listen, err)
	}
	if c, err = loadServeConfig("private"); err != nil || c.listen != ":8080" || c.secureCookies || !c.sweepEnabled {
		t.Fatalf("private: %v", err)
	}
	for name, extra := range map[string]map[string]string{
		"short key":           {"HUB_SECRET_KEY": "c2hvcnQ="},
		"no base url":         {"HUB_BASE_URL": ""},
		"certificate alone":   {"HUB_TLS_CERT_FILE": "/c"},
		"zero connections":    {"HUB_DB_MAX_CONNS": "0"},
		"oidc without client": {"HUB_OIDC_ISSUER": "https://id.example.test"},
	} {
		set(extra)
		if _, err := loadServeConfig("private"); err == nil {
			t.Errorf("%s accepted", name)
		}
		t.Setenv("HUB_OIDC_ISSUER", "")
	}
	set(map[string]string{"HUB_ADAPTER_URL": "http://ha-adapter:8090", "HUB_ADAPTER_KEY": "k", "HUB_HOME_REFRESH": ""})
	if c, err = loadServeConfig("public"); err != nil || c.adapterURL != "" || c.adapterKey != "" || c.homeRefresh != 30*time.Second {
		t.Errorf("public must not know the adapter: %q %v %v", c.adapterURL, c.homeRefresh, err)
	}
	set(map[string]string{"HUB_HOME_REFRESH": "1m"})
	if c, err = loadServeConfig("private"); err != nil || c.homeRefresh != time.Minute {
		t.Errorf("refresh interval: %v %v", c.homeRefresh, err)
	}
	for _, bad := range []string{"soon", "1s", "-30s"} {
		set(map[string]string{"HUB_HOME_REFRESH": bad})
		if _, err := loadServeConfig("private"); err == nil {
			t.Errorf("HUB_HOME_REFRESH=%s accepted", bad)
		}
	}
	set(nil)
	t.Setenv("HUB_HOME_REFRESH", "")
	if _, err := loadServeConfig("admin"); err == nil {
		t.Error("unknown listener accepted")
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

type patTransport string

func (p patTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(p))
	return http.DefaultTransport.RoundTrip(r)
}

// TestServePrivateEndToEnd runs the real wiring over PostgreSQL.
func TestServePrivateEndToEnd(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	accounts := identity.New(pool)
	if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult}); err != nil {
		t.Fatal(err)
	}
	token, connection, err := accounts.CreatePAT(ctx, nil, "adam", "test")
	if err != nil {
		t.Fatal(err)
	}

	addr := freeAddr(t)
	base := "http://" + addr
	for name, value := range map[string]string{
		"HUB_LISTEN": addr, "HUB_BASE_URL": base, "HUB_DATABASE_URL": pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", "HUB_METRICS_TOKEN": "m-token",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": "", "HUB_ADAPTER_URL": "",
		"HUB_OIDC_ISSUER": "", "HUB_DEMO": "true", "HUB_DB_MAX_CONNS": "",
	} {
		t.Setenv(name, value)
	}
	serveCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- runServe(serveCtx, []string{"--listener", "private"}) }()

	for start := time.Now(); checkHealth(ctx, base+"/readyz") != nil; time.Sleep(50 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("serve stopped: %v", err)
		default:
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("not ready")
		}
	}

	request := func(method, path, bearer, body string) (int, string) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	for _, c := range []struct {
		method, path, bearer, body string
		status                     int
		contains                   string
	}{
		{"GET", "/v1/me", token, "", 200, `"name":"adam"`},
		{"POST", "/v1/memories", token, `{"text":"Sobotní výlet na hrad"}`, 201, `"recipients":["Adam"]`},
		{"GET", "/v1/memories?q=v%C3%BDlet", token, "", 200, "výlet na hrad"},
		{"GET", "/v1/export", token, "", 200, "výlet na hrad"},
		{"POST", "/v1/tasks", token, `{"type":"text.summarize","space":"private","instruction":"Shrň týden","idempotency_key":"e2e"}`, 202, `"detail_path":"/tasks/`},
		{"GET", "/v1/tasks?state=queued", token, "", 200, "Shrň týden"},
		{"GET", "/v1/home/entities", token, "", 200, `"items":[]`},
		{"GET", "/metrics", "m-token", "", 200, `hubd_tasks{state="queued"} 1`},
		{"GET", "/static/style.css", "", "", 200, "{"},
		{"GET", "/oauth/login", "", "", 200, "<form"},
		{"GET", "/.well-known/oauth-protected-resource/mcp", "", "", 200, base + "/mcp"},
		{"GET", "/memories", "", "", 303, ""},
	} {
		status, body := request(c.method, c.path, c.bearer, c.body)
		if status != c.status || !strings.Contains(body, c.contains) {
			t.Errorf("%s %s: %d %.300s", c.method, c.path, status, body)
		}
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: base + "/mcp",
		HTTPClient: &http.Client{Transport: patTransport(token)}, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "memory_search", Arguments: map[string]any{"query": "hrad"}})
	if err != nil || res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "výlet na hrad") {
		t.Fatalf("mcp search: %+v %v", res, err)
	}
	if err := accounts.RevokeConnection(ctx, nil, connection.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "whoami"}); err == nil {
		t.Error("revoked connection still works in the open session")
	}

	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown did not finish")
	}
}

// While a restore or update is only being verified nothing may leave the Hub:
// the data may still be thrown away, a sent reminder cannot be taken back.
func TestServeSendersCanBeHeldBack(t *testing.T) {
	for _, tc := range []struct {
		name, senders string
		unconfirmed   bool // an update run by ./hub 1.2.0, which sets no HUB_SENDERS
	}{{"held by the setting", "false", false}, {"held until confirmed", "", true}, {"running", "", false}} {
		t.Run(tc.name, func(t *testing.T) {
			pool := dbtest.New(t)
			ctx := context.Background()
			prev := pgx.Identifier{pool.Config().ConnConfig.Database + "_prev"}.Sanitize()
			if tc.unconfirmed {
				if _, err := pool.Exec(ctx, "CREATE DATABASE "+prev); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if _, err := pool.Exec(ctx, "DROP DATABASE IF EXISTS "+prev); err != nil {
						t.Error(err)
					}
				})
			}
			addr := freeAddr(t)
			for name, value := range map[string]string{
				"HUB_LISTEN": addr, "HUB_BASE_URL": "http://" + addr, "HUB_DATABASE_URL": pool.Config().ConnString(),
				"HUB_APP_DB_PASSWORD": "", "HUB_SECRET_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32)),
				"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": "", "HUB_ADAPTER_URL": "",
				"HUB_OIDC_ISSUER": "", "HUB_DEMO": "true", "HUB_DB_MAX_CONNS": "", "HUB_SENDERS": tc.senders,
			} {
				t.Setenv(name, value)
			}
			serveCtx, stop := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- runServe(serveCtx, []string{"--listener", "private"}) }()
			defer func() {
				stop()
				if err := <-done; err != nil {
					t.Errorf("serve: %v", err)
				}
			}()
			for start := time.Now(); checkHealth(ctx, "http://"+addr+"/readyz") != nil; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 10*time.Second {
					t.Fatal("not ready")
				}
			}
			// The worker notes its regular jobs on its first round, at once.
			jobs := func() (n int) {
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM jobs`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			if tc.senders == "false" || tc.unconfirmed {
				time.Sleep(time.Second)
				if n := jobs(); n != 0 {
					t.Errorf("the worker ran: %d jobs", n)
				}
			}
			if tc.senders == "false" {
				return
			}
			if tc.unconfirmed { // ./hub confirms the update
				if _, err := pool.Exec(ctx, "DROP DATABASE "+prev); err != nil {
					t.Fatal(err)
				}
			}
			for start := time.Now(); jobs() == 0; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 20*time.Second {
					t.Fatal("the worker did not run")
				}
			}
		})
	}
}
