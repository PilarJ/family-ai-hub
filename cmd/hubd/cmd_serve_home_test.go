package main

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/home"
	"familyhub/internal/settings"
)

// Both real processes over one database: values reach home_states only while the
// public one runs, and only the private one talks to the adapter.
func TestServeRefreshesHomeForPublicListener(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	entities := []home.Entity{{Alias: "baterie", EntityID: "sensor.demo_battery_soc", Label: "Baterie"}}
	dir := settings.Dir(t.TempDir())
	if err := dir.SaveEntities(entities); err != nil {
		t.Fatal(err)
	}
	if err := dir.SaveTunnel(settings.Tunnel{PublicURL: "https://ai.example.test", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	ha := httptest.NewServer(home.NewSim("ha-token"))
	defer ha.Close()
	h, err := home.NewAdapter(home.AdapterConfig{Key: "adapter-key",
		Live: func() (string, string, []home.Entity) { return ha.URL, "ha-token", entities }})
	if err != nil {
		t.Fatal(err)
	}
	adapter := httptest.NewServer(h)
	defer adapter.Close()

	private, public, health := freeAddr(t), freeAddr(t), freeAddr(t)
	oldHealth := publicHealthAddr
	publicHealthAddr = health
	defer func() { publicHealthAddr = oldHealth }()
	for name, value := range map[string]string{
		"HUB_BASE_URL": "http://" + private, "HUB_TUNNEL_STATUS_FILE": "",
		"HUB_DATABASE_URL": pool.Config().ConnString(), "HUB_APP_DB_PASSWORD": "",
		"HUB_SECRET_KEY": "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=", "HUB_METRICS_TOKEN": "",
		"HUB_TLS_CERT_FILE": "", "HUB_TLS_KEY_FILE": "", "HUB_SETTINGS_DIR": string(dir),
		"HUB_ADAPTER_URL": adapter.URL, "HUB_ADAPTER_KEY": "adapter-key", "HUB_HOME_REFRESH": "5s",
		"HUB_OIDC_ISSUER": "", "HUB_DEMO": "false", "HUB_DB_MAX_CONNS": "",
	} {
		t.Setenv(name, value)
	}
	serveCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 2)
	running := 0
	defer func() {
		stop()
		for range running {
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("shutdown: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("shutdown did not finish")
			}
		}
	}()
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
	rows := func() (n int) {
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM home_states").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	start("private", private, "http://"+private+"/readyz")
	time.Sleep(300 * time.Millisecond)
	if rows() != 0 {
		t.Fatal("values refreshed although no public listener runs")
	}
	start("public", public, "http://"+health+"/readyz")
	for began := time.Now(); rows() != 1; time.Sleep(100 * time.Millisecond) {
		if time.Since(began) > 15*time.Second {
			t.Fatal("values not refreshed for the public listener")
		}
	}
}
