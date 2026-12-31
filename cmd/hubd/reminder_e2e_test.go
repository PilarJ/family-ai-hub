package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/home"
	"familyhub/internal/identity"
	"familyhub/internal/settings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// phoneHA is a Home Assistant with one phone. While held, it takes a message
// and never answers, as when the Hub dies in the middle of a delivery.
type phoneHA struct {
	mu   sync.Mutex
	held bool
	tags []string
	text string
}

func (p *phoneHA) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer ha-token" {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/api/services":
		_, _ = io.WriteString(w, `[{"domain":"notify","services":{"mobile_app_telefon_adam":{}}}]`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/services/notify/mobile_app_telefon_adam":
		raw, _ := io.ReadAll(r.Body)
		var m struct {
			Data struct {
				Tag string `json:"tag"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &m)
		p.mu.Lock()
		p.tags, p.text = append(p.tags, m.Data.Tag), p.text+string(raw)
		held := p.held
		p.mu.Unlock()
		if held {
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `[]`)
	default:
		_, _ = io.WriteString(w, `[]`)
	}
}

func (p *phoneHA) hold(on bool) { p.mu.Lock(); p.held = on; p.mu.Unlock() }

func (p *phoneHA) got() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.tags...)
}

// Scenario 1 of the acceptance as a client sees it: a real login, MCP and
// REST, the Hub stopped and started again over the same database, a delivery
// cut off in the middle and a household clock under control.
func TestReminderAcrossRestarts(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	now := famtest.Local(t, "2026-12-30 19:00")
	at := func(local string) { mu.Lock(); now = famtest.Local(t, local); mu.Unlock() }
	oldClock, oldInterval := familyClock, noticeInterval
	familyClock = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	noticeInterval = 30 * time.Millisecond
	defer func() { familyClock, noticeInterval = oldClock, oldInterval }()

	phone := &phoneHA{}
	ha := httptest.NewServer(phone)
	defer ha.Close()
	h, err := home.NewAdapter(home.AdapterConfig{Key: "adapter-key",
		Live: func() (string, string, []home.Entity) { return ha.URL, "ha-token", nil }})
	must(err)
	adapter := httptest.NewServer(h)
	defer adapter.Close()

	accounts := identity.New(pool)
	_, err = accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult})
	must(err)
	token, _, err := accounts.CreatePAT(ctx, nil, "adam", "test")
	must(err)
	_, err = pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES('modules','{"todo":true,"digest":true}') ON CONFLICT (key) DO UPDATE SET value=excluded.value`)
	must(err)
	found, err := home.NewService(home.ServiceConfig{Pool: pool, AdapterURL: adapter.URL, AdapterKey: "adapter-key"}).PushServices(ctx)
	must(err)
	_, err = pool.Exec(ctx, `INSERT INTO notify_devices(principal_id,service,instance,name,verified_at,created_at)
		SELECT id,$1,$2,'Telefon',now(),now() FROM principals WHERE name='adam'`, found.Services[0], found.Instance)
	must(err)

	addr := freeAddr(t)
	base := "http://" + addr
	for name, value := range map[string]string{
		"HUB_LISTEN": addr, "HUB_BASE_URL": base, "HUB_DATABASE_URL": pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef")), "HUB_METRICS_TOKEN": "", "HUB_TUNNEL_STATUS_FILE": "",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": string(settings.Dir(t.TempDir())),
		"HUB_ADAPTER_URL": adapter.URL, "HUB_ADAPTER_KEY": "adapter-key", "HUB_HOME_REFRESH": "5s",
		"HUB_OIDC_ISSUER": "", "HUB_DEMO": "false", "HUB_DB_MAX_CONNS": "", "HUB_GATEWAY_URL": "", "HUB_GATEWAY_KEY": "",
	} {
		t.Setenv(name, value)
	}
	start := func() (stop func()) {
		serveCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- runServe(serveCtx, []string{"--listener", "private"}) }()
		waitHealthy(t, base+"/readyz")
		stopped := false
		return func() {
			if stopped {
				return
			}
			stopped = true
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error("shutdown:", err)
				}
			case <-time.After(30 * time.Second):
				t.Error("shutdown did not finish")
			}
		}
	}
	rest := func(method, path string, in any, out any) int {
		t.Helper()
		var body io.Reader
		if in != nil {
			raw, err := json.Marshal(in)
			must(err)
			body = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, base+path, body)
		must(err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		must(err)
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
			}
		}
		return res.StatusCode
	}
	eventually := func(what string, ok func() bool) {
		t.Helper()
		for began := time.Now(); !ok(); time.Sleep(20 * time.Millisecond) {
			if time.Since(began) > 10*time.Second {
				t.Fatal("never happened: ", what)
			}
		}
	}
	quiet := func(want int) { // several rounds of the worker later nothing more came
		t.Helper()
		time.Sleep(10 * noticeInterval)
		if got := phone.got(); len(got) != want {
			t.Fatalf("%d messages, want %d", len(got), want)
		}
	}
	type saved struct {
		ID         string     `json:"id"`
		Title      string     `json:"title"`
		Status     string     `json:"status"`
		Visibility string     `json:"visibility"`
		DueAt      *time.Time `json:"due_at"`
		Reminder   struct {
			At    *time.Time `json:"at"`
			Count int        `json:"count"`
		} `json:"reminder"`
	}

	stop := start()
	defer func() { stop() }()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil).Connect(ctx,
		&mcp.StreamableClientTransport{Endpoint: base + "/mcp", HTTPClient: &http.Client{Transport: patTransport(token)}, DisableStandaloneSSE: true}, nil)
	must(err)
	create := func() (s saved) {
		t.Helper()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "todo_create",
			Arguments: map[string]any{"title": "Převzít nákup z Rohlíku", "due": "22:00", "request_id": "rohlik-1"}})
		must(err)
		raw, err := json.Marshal(res.StructuredContent)
		must(err)
		must(json.Unmarshal(raw, &s))
		if res.IsError || s.ID == "" {
			t.Fatalf("todo_create: %s", raw)
		}
		return s
	}
	made := create()
	want := time.Date(2026, 12, 30, 21, 0, 0, 0, time.UTC)
	if again := create(); again.ID != made.ID {
		t.Error("a repeated request made another task")
	}
	if made.DueAt == nil || !made.DueAt.Equal(want) || made.Visibility != "jen vy" || made.Reminder.Count != 1 {
		t.Fatalf("created: %+v", made)
	}
	_ = session.Close()

	at("2026-12-30 21:59")
	stop()
	stop = start()
	quiet(0)

	// The Hub stops while Home Assistant is taking the message over.
	phone.hold(true)
	at("2026-12-30 22:00")
	eventually("the first try", func() bool { return len(phone.got()) == 1 })
	stop()
	phone.hold(false)
	stop = start()
	quiet(1) // another Hub may still be sending it: the lease holds
	at("2026-12-30 22:03")
	eventually("the second try", func() bool { return len(phone.got()) == 2 })
	quiet(2)
	if tags := phone.got(); tags[0] != tags[1] || tags[0] == "" {
		t.Fatalf("the phone would show two messages: %v", tags)
	}
	var notices, deliveries int
	must(pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM notices), (SELECT count(*) FROM deliveries WHERE channel<>'hub' AND state='sent')`).Scan(&notices, &deliveries))
	if notices != 1 || deliveries != 1 {
		t.Fatalf("%d notices, %d deliveries", notices, deliveries)
	}

	var got saved
	if code := rest("POST", "/v1/todos/"+made.ID+"/snooze", map[string]any{"until": "22:15"}, &got); code != http.StatusOK {
		t.Fatal("snooze:", code)
	}
	if !got.DueAt.Equal(want) || got.Reminder.At == nil || !got.Reminder.At.Equal(want.Add(15*time.Minute)) {
		t.Fatalf("snoozed: %+v", got)
	}
	at("2026-12-30 22:05")
	if code := rest("POST", "/v1/todos/"+made.ID+"/complete", map[string]any{}, &got); code != http.StatusOK || got.Status != "done" {
		t.Fatal("complete:", code, got)
	}
	stop()
	stop = start()
	at("2026-12-30 22:16")
	quiet(2)

	// The morning digest the same way: planned by one Hub, told by the next one
	// over the same database, once.
	if code := rest("POST", "/v1/todos", map[string]any{"title": "Zavolat lékaři", "due": "2026-12-31"}, nil); code >= 300 {
		t.Fatal("task:", code)
	}
	if code := rest("PUT", "/v1/digest/settings", map[string]any{"enabled": true, "time": "07:00", "channel": "phone"}, nil); code != http.StatusOK {
		t.Fatal("digest:", code)
	}
	stop()
	at("2026-12-31 07:00")
	stop = start()
	eventually("the digest", func() bool { return len(phone.got()) == 3 })
	eventually("the record of it", func() bool { // stopped before this, the Hub rightly tries again
		var sent bool
		must(pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE kind='digest' AND state='sent')`).Scan(&sent))
		return sent
	})
	stop()
	stop = start()
	at("2026-12-31 07:05")
	quiet(3)
	var digests int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind='digest' AND state='sent'`).Scan(&digests))
	if digests != 1 {
		t.Fatal("digests sent:", digests)
	}

	phone.mu.Lock()
	defer phone.mu.Unlock()
	if strings.Contains(phone.text, "lékař") {
		t.Error("the private task of the digest reached Home Assistant")
	}
	if strings.Contains(phone.text, "Rohl") {
		t.Error("the private title reached Home Assistant")
	}
	var agents int
	must(pool.QueryRow(ctx, `SELECT count(*) FROM tasks`).Scan(&agents))
	if agents != 0 {
		t.Error("the agents' queue has it too")
	}
}
