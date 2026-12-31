package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"familyhub/internal/config"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"
)

func init() {
	commands["ha-adapter"] = command{i18n.T("čtení povolených entit z Home Assistantu"), runHAAdapter}
	commands["ha-sim"] = command{i18n.T("falešný Home Assistant pro demo"), runHASim}
}

func runHAAdapter(ctx context.Context, _ []string) error {
	var l config.Loader
	listen := l.String("HUB_LISTEN", ":8090")
	key, dir := l.Required("HUB_ADAPTER_KEY"), l.Required("HUB_SETTINGS_DIR")
	if err := l.Err(); err != nil {
		return err
	}
	handler, err := home.NewAdapter(home.AdapterConfig{Key: key, Live: liveHome(settings.Dir(dir)),
		Store: haStore{settings.Dir(dir)}})
	if err != nil {
		return err
	}
	var healing sync.WaitGroup
	healCtx, stop := context.WithCancel(ctx)
	defer func() { stop(); healing.Wait() }()
	healing.Go(func() { healHA(healCtx, settings.Dir(dir), settings.PollInterval) })
	slog.Info("ha adapter started", "listen", listen)
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, handler)}, "", "")
}

// haStore is the adapter's keeping of the Home Assistant connection.
type haStore struct{ dir settings.Dir }

func (s haStore) Stored() (string, string, error) {
	h, err := s.dir.HA()
	return h.URL, h.Token, err
}
func (s haStore) Save(u, token string) error { return s.dir.SaveHA(u, token) }
func (s haStore) Remove() error              { return s.dir.RemoveHA() }

// healHA keeps the copy of the token in line, after a save that could not or a
// change made by ./hub.
func healHA(ctx context.Context, dir settings.Dir, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	failing := false
	for {
		err := dir.SyncHA()
		if err != nil && !failing {
			slog.Warn("copy of the Home Assistant token not in line", "err", err)
		}
		failing = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// liveHome is the adapter's view of the settings.
func liveHome(dir settings.Dir) func() (string, string, []home.Entity) {
	ha := settings.NewCached("Home Assistant", settings.PollInterval, dir.HA)
	entities := settings.NewCached("entities", settings.PollInterval, dir.Entities)
	return func() (string, string, []home.Entity) {
		h := ha.Get()
		return h.URL, h.Token, entities.Get()
	}
}

func runHASim(ctx context.Context, _ []string) error {
	var l config.Loader
	listen, token := l.String("HUB_LISTEN", ":8123"), l.Required("HUB_HA_TOKEN")
	if err := l.Err(); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	sim := home.NewSim(token)
	// Optional: another battery level, so that two simulators can be told apart.
	if v := l.String("HUB_SIM_BATTERY", ""); v != "" {
		sim.SetState("sensor.demo_battery_soc", v, "%", time.Time{})
	}
	// Optional: load automations and scripts from a directory, or pretend that a
	// reload succeeds without loading anything.
	if dir := l.String("HUB_SIM_CONFIG_DIR", ""); dir != "" {
		sim.SetConfigDir(dir)
	}
	sim.SetIgnoreReload(l.Bool("HUB_SIM_IGNORE_RELOAD", false))
	if err := l.Err(); err != nil {
		return err
	}
	mux.Handle("/", sim)
	slog.Info("ha simulator started", "listen", listen)
	return serveAll(ctx, []*http.Server{newHTTPServer(listen, mux)}, "", "")
}
