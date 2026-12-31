package home

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
)

// remoteStack is what a tunnel installation runs: the private service with the
// adapter and the public one, which shares only the database.
func remoteStack(t *testing.T) (private, public *Service, sim *Sim, requests func() []string) {
	t.Helper()
	sim = NewSim(haToken)
	var mu sync.Mutex
	var seen []string
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Path)
		mu.Unlock()
		sim.ServeHTTP(w, r)
	}))
	t.Cleanup(ha.Close)
	h, err := NewAdapter(AdapterConfig{Key: key, Live: connection(ha.URL)})
	if err != nil {
		t.Fatal(err)
	}
	adapter := httptest.NewServer(h)
	t.Cleanup(adapter.Close)
	pool := stackPool(t)
	private = NewService(ServiceConfig{Pool: pool, AdapterURL: adapter.URL, AdapterKey: key, Live: fixed(entities), CacheMaxAge: time.Minute})
	public = NewService(ServiceConfig{Pool: pool, Live: fixed(entities), CacheMaxAge: time.Minute})
	return private, public, sim, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

func age(t *testing.T, s *Service, by time.Duration) {
	t.Helper()
	if _, err := s.cfg.Pool.Exec(context.Background(), `UPDATE home_states SET fetched_at = fetched_at - make_interval(secs => $1)`, by.Seconds()); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteReadServesRefreshedValues(t *testing.T) {
	private, public, sim, requests := remoteStack(t)
	ctx := context.Background()

	if _, err := public.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("before the first refresh: %v", err)
	}
	if err := private.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got := requests(); len(got) != 1 || got[0] != "/api/states" {
		t.Fatalf("one query for all states expected, got %v", got)
	}
	got, err := public.Read(ctx, reader, "baterie")
	if err != nil || got.Value != "76" || got.Stale || got.MeasuredAt.IsZero() || got.FetchedAt.IsZero() {
		t.Fatalf("%+v %v", got, err)
	}
	var rows int
	if err := public.cfg.Pool.QueryRow(ctx, "SELECT count(*) FROM home_states").Scan(&rows); err != nil || rows != len(entities) {
		t.Fatalf("only configured aliases may be stored: %d %v", rows, err)
	}

	// Refreshing grants nothing: rights are checked at every read.
	if _, err := public.Read(ctx, parent, "baterie"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("parent without home role: %v", err)
	}
	if _, err := public.Read(ctx, voice, "dvere"); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("voice, not allowed: %v", err)
	}

	age(t, public, 30*time.Second)
	if got, _ = public.Read(ctx, reader, "baterie"); got.Stale {
		t.Error("stale within the documented delay")
	}
	age(t, public, time.Minute)
	if got, _ = public.Read(ctx, reader, "baterie"); !got.Stale || got.Value != "76" {
		t.Errorf("after the delay: %+v", got)
	}

	// An unavailable entity keeps its last value and its old confirmation time.
	sim.SetState("sensor.demo_battery_soc", "unavailable", "", time.Now())
	if err := private.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _ = public.Read(ctx, reader, "baterie"); !got.Stale || got.Value != "76" {
		t.Errorf("unavailable entity: %+v", got)
	}
	if got, _ = public.Read(ctx, reader, "dvere"); got.Stale {
		t.Errorf("healthy entity: %+v", got)
	}
}

func TestRemovedAliasIsNotServed(t *testing.T) {
	private, public, _, _ := remoteStack(t)
	ctx := context.Background()
	if err := private.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	narrowed := NewService(ServiceConfig{Pool: public.cfg.Pool, Live: fixed(entities[1:])})
	if _, err := narrowed.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("removed alias still served: %v", err)
	}
	// The private process drops the row, so a public one with an older list has nothing.
	private.cfg.Live = fixed(entities[1:])
	if err := private.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := public.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("pruned alias: %v", err)
	}
}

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

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for start := time.Now(); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("timed out waiting for " + what)
		}
	}
}

func TestRefreshLoopOnlyForRemoteReaderAndQuietInOutage(t *testing.T) {
	private, public, sim, requests := remoteStack(t)
	log := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	defer slog.SetDefault(old)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() { cancel(); wg.Wait() }()
	wg.Go(func() { private.RunRefresh(ctx, 10*time.Millisecond) })

	time.Sleep(100 * time.Millisecond)
	if n := len(requests()); n != 0 {
		t.Fatalf("Home Assistant queried %d times without a public listener", n)
	}
	wg.Go(func() { public.RunRemoteHeartbeat(ctx, 10*time.Millisecond) })
	eventually(t, "a refreshed value", func() bool {
		got, err := public.Read(ctx, reader, "baterie")
		return err == nil && got.Value == "76"
	})

	sim.SetDown(true)
	eventually(t, "the outage to be logged", func() bool { return strings.Contains(log.String(), "home refresh failed") })
	before := len(requests())
	eventually(t, "more attempts", func() bool { return len(requests()) >= before+5 })
	if n := strings.Count(log.String(), "level=WARN"); n != 1 {
		t.Errorf("%d warnings during one outage:\n%s", n, log.String())
	}
	if got, err := public.Read(ctx, reader, "baterie"); err != nil || got.Value != "76" {
		t.Errorf("last value lost: %+v %v", got, err)
	}
	sim.SetDown(false)
	eventually(t, "recovery", func() bool { return strings.Contains(log.String(), "home refresh recovered") })
}

func TestAdapterList(t *testing.T) {
	sim := NewSim(haToken)
	ha := httptest.NewServer(sim)
	defer ha.Close()
	h, err := NewAdapter(AdapterConfig{Key: key, Live: connection(ha.URL)})
	if err != nil {
		t.Fatal(err)
	}
	for token, status := range map[string]int{"": 401, haToken: 401, key: 200} {
		req := httptest.NewRequest("GET", "/entities", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != status {
			t.Errorf("token %q: %d", token, rec.Code)
		}
		if strings.Contains(body, "sensor.") || strings.Contains(body, "temperature") || strings.Contains(body, haToken) {
			t.Errorf("response shows more than the aliases: %s", body)
		}
	}
}

// N24: a stored value belongs to the entity it was read from, not to the alias.
func TestRemappedAliasDoesNotServeTheOldEntity(t *testing.T) {
	private, public, _, _ := remoteStack(t)
	ctx := context.Background()
	if err := private.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	moved := slices.Clone(entities)
	moved[0].EntityID = "sensor.demo_other_battery"

	// The public listener after the change of configuration.
	remapped := NewService(ServiceConfig{Pool: public.cfg.Pool, Live: fixed(moved)})
	if got, err := remapped.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("value of the old entity served: %+v %v", got, err)
	}
	// An adapter that still reads the old entity must not be taken for the new one,
	// neither live nor by the refresh.
	behind := NewService(ServiceConfig{Pool: public.cfg.Pool, AdapterURL: private.cfg.AdapterURL, AdapterKey: key, Live: fixed(moved)})
	if got, err := behind.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("live value of the old entity served: %+v %v", got, err)
	}
	if err := behind.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := remapped.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("refresh bound the old value to the new entity: %+v %v", got, err)
	}
	// A row written before the binding existed is not trusted either.
	if _, err := public.cfg.Pool.Exec(ctx, `UPDATE home_states SET entity_id=''`); err != nil {
		t.Fatal(err)
	}
	if _, err := public.Read(ctx, reader, "baterie"); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("unbound row served: %v", err)
	}
}
