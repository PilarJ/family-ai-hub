package home

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	haToken = "ha-token"
	key     = "adapter-key"
)

var entities = []Entity{
	{Alias: "baterie", EntityID: "sensor.demo_battery_soc", Label: "Nabití baterie", VoiceAllowed: true, StaleAfter: Duration(15 * time.Minute)},
	{Alias: "dvere", EntityID: "binary_sensor.demo_front_door", Label: "Dveře", Unit: "stav"},
}

func who(profile domain.Profile, roles ...domain.Access) *domain.Identity {
	return &domain.Identity{Principal: domain.Principal{Profile: profile}, Access: roles}
}

var (
	homeSpace = domain.Space{ID: "h", Kind: domain.SpaceHome, Slug: "home"}
	reader    = who(domain.ProfileAdult, domain.Access{Space: homeSpace, Role: domain.RoleHomeReader})
	admin     = who(domain.ProfileAdult, domain.Access{Space: homeSpace, Role: domain.RoleHomeAdmin})
	// identity gives the microphone a role in the family space only.
	voice   = who(domain.ProfileVoice, domain.Access{Space: domain.Space{ID: "f", Kind: domain.SpaceFamily}, Role: domain.RoleVoice})
	revoked = who(domain.ProfileVoice)
	parent  = who(domain.ProfileAdult, domain.Access{Space: domain.Space{ID: "p", Kind: domain.SpaceParents}, Role: domain.RoleParent})
)

func stackPool(t *testing.T) *pgxpool.Pool { return dbtest.New(t) }

// fixed is a configuration that does not change.
func fixed(list []Entity) func() []Entity { return func() []Entity { return list } }

// connection is the adapter pointed at a Home Assistant with the test entities.
func connection(url string) func() (string, string, []Entity) {
	return func() (string, string, []Entity) { return url, haToken, entities }
}

// stack is simulator <- adapter <- service.
func stack(t *testing.T) (*Service, *Sim, *httptest.Server) {
	t.Helper()
	sim := NewSim(haToken)
	ha := httptest.NewServer(sim)
	t.Cleanup(ha.Close)
	h, err := NewAdapter(AdapterConfig{Key: key, Live: connection(ha.URL)})
	if err != nil {
		t.Fatal(err)
	}
	adapter := httptest.NewServer(h)
	t.Cleanup(adapter.Close)
	return NewService(ServiceConfig{Pool: stackPool(t), AdapterURL: adapter.URL, AdapterKey: key, Live: fixed(entities), Demo: true}), sim, adapter
}

func TestServiceRead(t *testing.T) {
	s, sim, _ := stack(t)
	ctx := context.Background()

	got, err := s.Read(ctx, reader, "baterie")
	if err != nil || got.Value == "" || got.Unit != "%" || got.Stale || !got.Demo || got.Label != "Nabití baterie" || time.Since(got.MeasuredAt) > time.Minute {
		t.Fatalf("%+v %v", got, err)
	}
	if got, err := s.Read(ctx, admin, "dvere"); err != nil || got.Unit != "stav" {
		t.Fatalf("%+v %v", got, err)
	}

	// Refusals are indistinguishable from unknown aliases.
	for name, c := range map[string]struct {
		id    *domain.Identity
		alias string
	}{
		"parent without home role": {parent, "baterie"}, "voice, not allowed": {voice, "dvere"},
		"unknown alias": {reader, "nic"}, "entity id instead of alias": {reader, "sensor.demo_battery_soc"}, "nobody": {nil, "baterie"},
		"voice without membership": {revoked, "baterie"},
	} {
		if _, err := s.Read(ctx, c.id, c.alias); !errors.Is(err, domain.ErrNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.Read(ctx, voice, "baterie"); err != nil {
		t.Error(err)
	}

	for id, n := range map[*domain.Identity]int{reader: 2, voice: 1, parent: 0} {
		list, err := s.Aliases(ctx, id)
		if err != nil || len(list) != n {
			t.Errorf("aliases %d %v, want %d", len(list), err, n)
		}
	}

	// Outage: the last value, marked stale, with its original measurement time.
	got, err = s.Read(ctx, reader, "baterie") // the value the outage must return
	if err != nil {
		t.Fatal(err)
	}
	sim.SetDown(true)
	old, err := s.Read(ctx, reader, "baterie")
	if err != nil || !old.Stale || old.Value != got.Value || !old.MeasuredAt.Equal(got.MeasuredAt.Truncate(time.Microsecond)) {
		t.Fatalf("%+v %v (was %+v)", old, err, got)
	}
	if _, err := s.Read(ctx, parent, "baterie"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatal("cache bypasses access")
	}
}

func TestServiceStaleAndUnavailable(t *testing.T) {
	s, sim, adapter := stack(t)
	ctx := context.Background()

	sim.SetDown(true)
	if _, err := s.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatal(err)
	}
	sim.SetDown(false)

	sim.SetState("sensor.demo_battery_soc", "50", "%", time.Now().Add(-time.Hour))
	got, err := s.Read(ctx, reader, "baterie")
	if err != nil || !got.Stale || got.Value != "50" {
		t.Fatalf("old measurement not stale: %+v %v", got, err)
	}
	// "unavailable" in Home Assistant must not replace the last value.
	sim.SetState("sensor.demo_battery_soc", "unavailable", "", time.Now())
	got, err = s.Read(ctx, reader, "baterie")
	if err != nil || !got.Stale || got.Value != "50" {
		t.Fatalf("%+v %v", got, err)
	}
	adapter.Close()
	if got, err = s.Read(ctx, reader, "baterie"); err != nil || !got.Stale {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestAdapterRefuses(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		NewSim(haToken).ServeHTTP(w, r)
	}))
	defer ha.Close()
	h, err := NewAdapter(AdapterConfig{Key: key, Live: connection(ha.URL)})
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, token string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body, _ := io.ReadAll(rec.Body)
		return rec.Code, string(body)
	}
	for _, c := range []struct {
		method, path, token string
		status              int
	}{
		{"GET", "/entities/baterie", "", 401},
		{"GET", "/entities/baterie", haToken, 401},
		{"GET", "/entities/sensor.demo_battery_soc", key, 404},
		{"GET", "/entities/baterie/../../api/config", key, 404},
		{"GET", "/api/states/sensor.demo_battery_soc", key, 404},
		{"GET", "/entities/..%2F..%2Fapi%2Fconfig", key, 404},
		{"POST", "/entities/baterie", key, 405},
		{"POST", "/api/services/homeassistant/restart", key, 404},
	} {
		if status, _ := do(c.method, c.path, c.token); status != c.status && !(status == 307 || status == 301) {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, status, c.status)
		}
	}
	if len(seen) != 0 {
		t.Fatalf("refused requests reached HA: %v", seen)
	}
	status, body := do("GET", "/entities/baterie", key)
	if status != 200 || strings.Contains(body, haToken) || strings.Contains(body, "sensor.") {
		t.Fatalf("%d %s", status, body)
	}
	if _, err := NewAdapter(AdapterConfig{Live: connection(ha.URL)}); err == nil {
		t.Fatal("adapter without a key")
	}
}

func TestSim(t *testing.T) {
	sim := NewSim(haToken)
	do := func(method, path, token string) (int, []byte) {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		sim.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	if status, _ := do("GET", "/api/states/sensor.x", "wrong"); status != 401 {
		t.Fatal(status)
	}
	if status, _ := do("GET", "/api/states/nonsense", haToken); status != 404 {
		t.Fatal(status)
	}
	_, body := do("POST", "/api/config/core/check_config", haToken)
	var check struct{ Result string }
	if json.Unmarshal(body, &check) != nil || check.Result != "valid" {
		t.Fatal(string(body))
	}
	for _, p := range []string{"automation", "script", "scene", "template"} {
		if status, _ := do("POST", "/api/services/"+p+"/reload", haToken); status != 200 {
			t.Fatal(p, status)
		}
	}
	if status, _ := do("POST", "/api/services/lock/unlock", haToken); status != 404 {
		t.Fatal(status)
	}
}

func TestLoadEntities(t *testing.T) {
	if list, err := LoadEntities("../../config/demo/entities.json"); err != nil || len(list) < 4 || list[0].StaleAfter == 0 {
		t.Fatal(list, err)
	}
	for name, raw := range map[string]string{
		"bad alias":     `[{"alias":"A b","entity_id":"sensor.x","label":"l"}]`,
		"bad entity":    `[{"alias":"a","entity_id":"sensor.x/../config","label":"l"}]`,
		"duplicate":     `[{"alias":"a","entity_id":"sensor.x","label":"l"},{"alias":"a","entity_id":"sensor.y","label":"l"}]`,
		"unknown field": `[{"alias":"a","entity_id":"sensor.x","label":"l","voice":true}]`,
		"bad duration":  `[{"alias":"a","entity_id":"sensor.x","label":"l","stale_after":"soon"}]`,
		"no label":      `[{"alias":"a","entity_id":"sensor.x"}]`,
		"two values":    `[] []`,
	} {
		p := filepath.Join(t.TempDir(), "e.json")
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadEntities(p); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
