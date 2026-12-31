package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
	"familyhub/internal/identity"
	"familyhub/internal/settings"
)

// Both real processes, which share nothing but the settings and the status
// file: remote access is switched on from the web only once the running public
// service has said that it serves the address.
func TestRemoteAccessNeedsTheRunningPublicService(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	accounts := identity.New(pool)
	const password = "velmi-tajne-heslo-42"
	if _, err := accounts.CreatePrincipal(ctx, nil, domain.NewPrincipal{Name: "adam", DisplayName: "adam", Profile: domain.ProfileAdult, IsOwner: true}); err != nil {
		t.Fatal(err)
	}
	invite, _, err := accounts.CreateInvite(ctx, nil, "adam", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := accounts.AcceptInvite(ctx, invite, password, domain.AudiencePrivate); err != nil {
		t.Fatal(err)
	}

	dir := settings.Dir(t.TempDir())
	private, public, health := freeAddr(t), freeAddr(t), freeAddr(t)
	oldHealth, oldWait := publicHealthAddr, publicConfirmWait
	publicHealthAddr, publicConfirmWait = health, 3*time.Second
	t.Cleanup(func() { publicHealthAddr, publicConfirmWait = oldHealth, oldWait })
	for name, value := range map[string]string{
		"HUB_BASE_URL": "http://" + private, "HUB_TUNNEL_STATUS_FILE": "",
		"HUB_PUBLIC_STATUS_FILE": filepath.Join(t.TempDir(), "check.json"),
		"HUB_DATABASE_URL":       pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", "HUB_METRICS_TOKEN": "",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": string(dir),
		"HUB_ADAPTER_URL": "", "HUB_ADAPTER_KEY": "", "HUB_OIDC_ISSUER": "", "HUB_DEMO": "false",
		"HUB_DB_MAX_CONNS": "", "HUB_HOME_REFRESH": "",
	} {
		t.Setenv(name, value)
	}
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 2)
	running := 0
	t.Cleanup(func() {
		stop()
		for range running {
			<-done
		}
	})
	start := func(listener, listen, healthURL string) {
		t.Setenv("HUB_LISTEN", listen)
		running++
		go func() { done <- runServe(serveCtx, []string{"--listener", listener}) }()
		for began := time.Now(); checkHealth(ctx, healthURL) != nil; time.Sleep(50 * time.Millisecond) {
			if time.Since(began) > 10*time.Second {
				t.Fatal(listener + " not ready")
			}
		}
	}
	start("private", private, "http://"+private+"/readyz")

	base := "http://" + private
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, form url.Values) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", base)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	post("/oauth/login", url.Values{"name": {"adam"}, "password": {password}, "return_to": {"/memories"}})
	enable := func(address string) int {
		return post("/settings/remote", url.Values{"public_url": {address}, "token": {strings.Repeat("eyJabc", 10)},
			"password": {password}, "sure": {"1"}})
	}

	// Nobody can take the configuration over: nothing is enabled.
	if code := enable("https://hub.example.cz"); code != http.StatusBadRequest {
		t.Fatalf("without a public service: %d", code)
	}
	for _, name := range []string{settings.TunnelFile, settings.TunnelTokenFile, "shared/public_check.json"} {
		if _, err := os.Stat(filepath.Join(string(dir), name)); !os.IsNotExist(err) {
			t.Fatal("left after a refused enable:", name)
		}
	}

	start("public", public, "http://"+health+"/readyz")
	for _, address := range []string{"https://hub.example.cz", "https://other.example.cz"} {
		if code := enable(address); code != http.StatusSeeOther {
			t.Fatalf("with a public service: %d", code)
		}
		if tn, err := dir.Tunnel(); err != nil || !tn.Enabled || tn.PublicURL != address {
			t.Fatal(tn, err)
		}
	}
}

// A check that fails enables nothing, and only a fresh, well formed candidate
// is looked at.
func TestPublicConfirmation(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	dir := settings.Dir(t.TempDir())
	status := filepath.Join(t.TempDir(), "check.json")
	oldWait := publicConfirmWait
	publicConfirmWait = time.Second
	defer func() { publicConfirmWait = oldWait }()

	// Left from before, by nobody waiting any more.
	if err := dir.SaveCandidate(settings.Candidate{Nonce: "old", PublicURL: "https://old.example.cz", At: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	var checked []string
	var mu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		answerPublicChecks(ctx, dir, status, 10*time.Millisecond, func(_ context.Context, u string) error {
			mu.Lock()
			defer mu.Unlock()
			checked = append(checked, u)
			if u == "https://bad.example.cz" {
				return errors.New("secret detail")
			}
			return nil
		})
	}()
	defer func() { stop(); <-done }()

	confirm := confirmPublic(dir, status)
	if err := confirm(ctx, "https://good.example.cz"); err != nil {
		t.Fatal(err)
	}
	err := confirm(ctx, "https://bad.example.cz")
	if err == nil || strings.Contains(err.Error(), "secret detail") {
		t.Fatal("failed check:", err)
	}
	// An answer to another question is no answer.
	stop()
	<-done
	if err := confirm(context.Background(), "https://good.example.cz"); err == nil {
		t.Fatal("an old answer counted")
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(checked, " ") != "https://good.example.cz https://bad.example.cz" {
		t.Fatal("checked", checked)
	}
	if err := confirmPublic(dir, "")(context.Background(), "https://good.example.cz"); err == nil {
		t.Fatal("confirmed without a status file")
	}
}
