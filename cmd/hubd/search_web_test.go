package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/identity"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The search box over the real wiring: two members never see each other's
// notes or tasks, and what was typed reaches neither a log nor the audit.
func TestSearchBoxEndToEnd(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	accounts := identity.New(pool)
	const password = "velmi-tajne-heslo-42"
	for _, in := range []domain.NewPrincipal{{Name: "adam", DisplayName: "adam", Profile: domain.ProfileAdult},
		{Name: "eva", DisplayName: "eva", Profile: domain.ProfileAdult},
		{Name: "matysek", DisplayName: "matysek", Profile: domain.ProfileChild, Guardians: []string{"adam"}}} {
		if _, err := accounts.CreatePrincipal(ctx, nil, in); err != nil {
			t.Fatal(err)
		}
	}
	logs := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	addr := freeAddr(t)
	base := "http://" + addr
	for name, value := range map[string]string{
		"HUB_LISTEN": addr, "HUB_BASE_URL": base, "HUB_DATABASE_URL": pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", "HUB_METRICS_TOKEN": "",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": t.TempDir(), "HUB_ADAPTER_URL": "",
		"HUB_OIDC_ISSUER": "", "HUB_DEMO": "false", "HUB_DB_MAX_CONNS": "",
	} {
		t.Setenv(name, value)
	}
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(serveCtx, []string{"--listener", "private"}) }()
	t.Cleanup(func() { stop(); <-done })
	for start := time.Now(); checkHealth(ctx, base+"/readyz") != nil; time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 10*time.Second {
			t.Fatal("not ready")
		}
	}

	member := func(name string) (*http.Client, string) {
		invite, _, err := accounts.CreateInvite(ctx, nil, name, 0)
		if err != nil {
			t.Fatal(err)
		}
		token, _, err := accounts.AcceptInvite(ctx, invite, password, domain.AudiencePrivate)
		if err != nil {
			t.Fatal(err)
		}
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar}
		res, err := c.PostForm(base+"/oauth/login", url.Values{"name": {name}, "password": {password}, "return_to": {"/memories"}})
		if err != nil || res.StatusCode != 200 {
			t.Fatal(err, res)
		}
		res.Body.Close()
		return c, token
	}
	send := func(c *http.Client, path string, form url.Values, accept string) (int, string) {
		req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", accept)
		req.Header.Set("Origin", base)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(raw)
	}
	adam, adamToken := member("adam")
	eva, _ := member("eva")
	child, _ := member("matysek")

	for who, c := range map[string]*http.Client{"adam": adam, "eva": eva, "matysek": child} {
		status, body := send(c, "/search/save", url.Values{"text": {"zahradnictví patří " + who}}, "application/json")
		if status != 200 || !strings.Contains(body, "/memories/") {
			t.Fatal(who, status, body)
		}
	}
	// A task of adam's, so that both kinds are searched.
	req, _ := http.NewRequest(http.MethodPost, base+"/v1/tasks", strings.NewReader(
		`{"type":"text.summarize","space":"private","instruction":"Shrň zahradnictví adam úkol","idempotency_key":"s1"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+adamToken)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatal(err, res)
	}
	for who, c := range map[string]*http.Client{"adam": adam, "eva": eva, "matysek": child} {
		status, body := send(c, "/search", url.Values{"q": {"zahradnictv"}}, "application/json")
		if status != 200 || !strings.Contains(body, "patří "+who) {
			t.Fatal(who, status, body)
		}
		for _, other := range []string{"adam", "eva", "matysek"} {
			if other != who && strings.Contains(body, other) {
				t.Errorf("%s sees what is %s's: %s", who, other, body)
			}
		}
		if got := strings.Contains(body, "/tasks/"); got != (who == "adam") {
			t.Errorf("%s: task hit %v: %s", who, got, body)
		}
		if status, page := send(c, "/search", url.Values{"q": {"zahradnictv"}}, "text/html"); status != 200 || !strings.Contains(page, "patří "+who) {
			t.Error(who, status)
		}
	}

	if _, body := send(adam, "/search", url.Values{"q": {"tajnyvyraz"}}, "application/json"); !strings.Contains(body, "Nic jsme nenašli") {
		t.Error(body)
	}
	if strings.Contains(logs.String(), "tajnyvyraz") || strings.Contains(logs.String(), "zahradnictv") {
		t.Error("a query or a note in the log")
	}
	var audited int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit a WHERE a::text ILIKE '%tajnyvyraz%' OR a::text ILIKE '%zahradnictv%'`).Scan(&audited); err != nil || audited != 0 {
		t.Error("a query or a note in the audit", audited, err)
	}

}
