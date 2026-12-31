package home

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type liveConfig struct {
	mu         sync.Mutex
	url, token string
	entities   []Entity
}

func (c *liveConfig) get() (string, string, []Entity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.url, c.token, c.entities
}

func (c *liveConfig) set(url, token string, entities []Entity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.url, c.token, c.entities = url, token, entities
}

func liveAdapter(t *testing.T) (*liveConfig, *Service, string) {
	t.Helper()
	c := &liveConfig{}
	h, err := NewAdapter(AdapterConfig{Key: "adapter-key", Live: c.get})
	if err != nil {
		t.Fatal(err)
	}
	a := httptest.NewServer(h)
	t.Cleanup(a.Close)
	return c, NewService(ServiceConfig{AdapterURL: a.URL, AdapterKey: "adapter-key"}), a.URL
}

func TestAdapterTakesChangesWithoutRestart(t *testing.T) {
	ha := httptest.NewServer(NewSim("ha-token"))
	defer ha.Close()
	c, s, url := liveAdapter(t)
	ctx := context.Background()

	res, err := http.Get(url + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatal("unconfigured adapter must be healthy", err)
	}
	res.Body.Close()
	if _, err := s.Catalog(ctx); !IsNotConnected(err) {
		t.Fatalf("catalog without a connection: %v", err)
	}
	if got, err := s.Test(ctx, "", ""); err != nil || got != TestNotConfigured {
		t.Fatal(got, err)
	}

	c.set(ha.URL, "ha-token", nil)
	list, err := s.Catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(e CatalogEntry) bool { return e.ID == "sensor.demo_battery_soc" })
	if i < 0 || list[i].State != "76" || list[i].Unit != "%" {
		t.Fatalf("catalog %v", list)
	}
	e := Entity{Alias: "baterie", EntityID: "sensor.demo_battery_soc", Label: "Baterie"}
	if _, err := s.fetch(ctx, e); err == nil {
		t.Fatal("unlisted alias read")
	}
	c.set(ha.URL, "ha-token", []Entity{e})
	if r, err := s.fetch(ctx, e); err != nil || r.Value != "76" {
		t.Fatal(r, err)
	}
	c.set("", "", []Entity{e})
	if _, err := s.fetch(ctx, e); !IsNotConnected(err) {
		t.Fatalf("after disconnect: %v", err)
	}
}

func TestConnectionTest(t *testing.T) {
	ha := httptest.NewServer(NewSim("ha-token"))
	defer ha.Close()
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.Header.Get("Authorization"), "ha-token") {
			leaked.Add(1)
		}
		_, _ = io.WriteString(w, "<html>router</html>")
	}))
	defer other.Close()
	redirecting := httptest.NewServer(http.RedirectHandler(other.URL+"/api/", http.StatusFound))
	defer redirecting.Close()

	c, s, adapter := liveAdapter(t)
	c.set(ha.URL, "ha-token", nil)
	for _, tc := range []struct{ name, url, token, want string }{
		{"stored", "", "", TestOK},
		{"same address, stored token", ha.URL + "/", "", TestOK},
		{"new token", "", "wrong", TestUnauthorized},
		{"given", ha.URL, "ha-token", TestOK},
		{"stored token stays at its address", other.URL, "", TestTokenNeeded},
		{"not home assistant", other.URL, "x", TestNotHA},
		{"redirect", redirecting.URL, "x", TestRedirect},
		{"file scheme", "file:///etc/passwd", "x", TestInvalidURL},
		{"gopher", "gopher://127.0.0.1:1", "x", TestInvalidURL},
		{"credentials", "http://a:b@127.0.0.1:1", "x", TestInvalidURL},
		{"query", "http://127.0.0.1:1/?x=1", "x", TestInvalidURL},
		{"closed port", "http://127.0.0.1:1", "x", TestUnreachable},
	} {
		got, err := s.Test(context.Background(), tc.url, tc.token)
		if err != nil || got != tc.want {
			t.Errorf("%s: %q %v, want %q", tc.name, got, err, tc.want)
		}
	}
	if leaked.Load() != 0 {
		t.Fatal("stored token sent to another address")
	}

	for _, req := range []struct{ method, path string }{{"POST", "/v1/test"}, {"GET", "/v1/entities"}} {
		r, _ := http.NewRequest(req.method, adapter+req.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer wrong")
		res, err := http.DefaultClient.Do(r)
		if err != nil || res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s without the key: %v %v", req.path, res.StatusCode, err)
		}
		res.Body.Close()
	}
	r, _ := http.NewRequest("POST", adapter+"/v1/test", strings.NewReader(`{"token":"`+strings.Repeat("a", 64<<10)+`"}`))
	r.Header.Set("Authorization", "Bearer adapter-key")
	res, err := http.DefaultClient.Do(r)
	if err != nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body: %v %v", res.StatusCode, err)
	}
	res.Body.Close()
}
