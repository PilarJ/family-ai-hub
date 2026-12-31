package home

// The public listener must never reach Home Assistant, the adapter or a token,
// so a remote home_read is answered from home_states. The private process keeps
// that table current, but only while a public one announces itself. The
// announcement is a shared advisory lock: PostgreSQL drops it with the
// connection, so nothing is left behind when the public process stops.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var errNotConnected = errors.New("home assistant is not connected")

// DefaultRefreshInterval is how often values are refreshed for remote readers.
const DefaultRefreshInterval = 30 * time.Second

// CacheMaxAge is the documented delay after which a stored value is stale:
// three intervals, so one missed refresh does not flag it.
func CacheMaxAge(interval time.Duration) time.Duration { return 3 * interval }

const remoteReaderLock = `hashtextextended('familyhub.home.remote-reader', 0)`

// Refresh stores the current value of every configured alias with one adapter
// request. An entity without a value keeps its old row, which then ages. The
// answer is read and stored entity by entity: lists that are each within their
// limit must not be too much together.
func (s *Service) Refresh(ctx context.Context) error {
	res, err := s.get(ctx, "/entities")
	if errors.Is(err, errNotConnected) {
		// Values of a disconnected home are not to be served any more.
		_, err = s.cfg.Pool.Exec(ctx, `DELETE FROM home_states`)
		return err
	}
	if err != nil {
		return err
	}
	defer res.Body.Close()
	entities := s.entities()
	dec := json.NewDecoder(io.LimitReader(res.Body, int64(len(entities)+1)*maxReadingBytes))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return errors.New("readings are not a list")
	}
	now := time.Now().UTC()
	var refused error // one that cannot be stored stops no other
	for dec.More() {
		var r reading
		if err := dec.Decode(&r); err != nil {
			return errors.Join(refused, err)
		}
		i := slices.IndexFunc(entities, func(e Entity) bool { return e.Alias == r.Alias && e.source() == r.Source })
		if r.MeasuredAt.IsZero() || i < 0 {
			continue
		}
		if err := s.store(ctx, entities[i], r, now); err != nil && refused == nil {
			refused = err
		}
	}
	if _, err := dec.Token(); err != nil {
		return errors.Join(refused, err)
	}
	return refused
}

// maxReadingBytes is room for one reading: its list and the few short fields.
const maxReadingBytes = maxSeriesBytes + 16<<10

// Prune forgets stored values of aliases that are no longer configured.
func (s *Service) Prune(ctx context.Context) error {
	aliases := []string{} // not nil: an empty list must delete every row
	for _, e := range s.entities() {
		aliases = append(aliases, e.Alias)
	}
	_, err := s.cfg.Pool.Exec(ctx, `DELETE FROM home_states WHERE alias <> ALL($1)`, aliases)
	return err
}

func (s *Service) store(ctx context.Context, e Entity, r reading, fetchedAt time.Time) error {
	series := []byte(r.Series)
	if len(series) > maxSeriesBytes {
		series = nil
	}
	_, err := s.cfg.Pool.Exec(ctx, `INSERT INTO home_states(alias,value,unit,measured_at,fetched_at,entity_id,series,series_source)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT (alias) DO UPDATE
		SET entity_id=excluded.entity_id, value=excluded.value, unit=excluded.unit, measured_at=excluded.measured_at, fetched_at=excluded.fetched_at,
			series=excluded.series, series_source=excluded.series_source`,
		r.Alias, r.Value, r.Unit, r.MeasuredAt.UTC(), fetchedAt, e.EntityID, series, r.Source)
	return err
}

// RunRefresh is the private process's loop. It returns at once without an
// adapter (or with a fixed empty list), asks Home Assistant nothing while no public process runs, and logs an
// outage once, not every interval.
func (s *Service) RunRefresh(ctx context.Context, interval time.Duration) {
	var pruned []Entity
	first := true
	prune := func() {
		list := s.entities()
		if !first && slices.Equal(list, pruned) {
			return
		}
		if err := s.Prune(ctx); err != nil {
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "home state cleanup failed", "err", err)
			}
			return
		}
		first, pruned = false, slices.Clone(list)
	}
	if s.cfg.AdapterURL == "" || s.cfg.Live == nil {
		prune()
		return
	}
	failing := false
	every(ctx, interval, func() {
		prune()
		if len(s.entities()) == 0 {
			return
		}
		err := s.refreshForRemote(ctx)
		switch {
		case ctx.Err() != nil:
		case err != nil && !failing:
			slog.WarnContext(ctx, "home refresh failed", "err", err)
		case err == nil && failing:
			slog.InfoContext(ctx, "home refresh recovered")
		}
		failing = err != nil
	})
}

func (s *Service) refreshForRemote(ctx context.Context) error {
	var alone bool // the exclusive lock is free, so nobody holds the shared one
	if err := s.cfg.Pool.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(`+remoteReaderLock+`)`).Scan(&alone); err != nil {
		return err
	}
	if alone {
		return nil
	}
	return s.Refresh(ctx)
}

// RunRemoteHeartbeat is the public process's loop: it holds the announcement on
// its own connection and takes it again if that connection is lost.
func (s *Service) RunRemoteHeartbeat(ctx context.Context, interval time.Duration) {
	var conn *pgx.Conn
	disconnect := func() {
		if conn == nil {
			return
		}
		closing, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closing)
		conn = nil
	}
	defer disconnect()
	failing := false
	every(ctx, interval, func() {
		if s.cfg.Announce != nil && !s.cfg.Announce() {
			disconnect()
			return
		}
		err := func() error {
			if conn != nil {
				return conn.Ping(ctx)
			}
			pooled, err := s.cfg.Pool.Acquire(ctx)
			if err != nil {
				return err
			}
			conn = pooled.Hijack()
			_, err = conn.Exec(ctx, `SELECT pg_advisory_lock_shared(`+remoteReaderLock+`)`)
			return err
		}()
		if err != nil {
			disconnect()
			if !failing && ctx.Err() == nil {
				slog.WarnContext(ctx, "home refresh request not announced", "err", err)
			}
		}
		failing = err != nil
	})
}

// every runs f now and then once per interval until ctx ends.
func every(ctx context.Context, interval time.Duration, f func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		f()
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

func (s *Service) get(ctx context.Context, path string) (*http.Response, error) {
	return s.do(ctx, s.http, http.MethodGet, path, nil)
}

// do calls the adapter.
func (s *Service) do(ctx context.Context, client *http.Client, method, path string, body io.Reader) (*http.Response, error) {
	if s.cfg.AdapterURL == "" {
		return nil, errors.New("adapter not configured")
	}
	req, err := http.NewRequestWithContext(ctx, method, s.cfg.AdapterURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.cfg.AdapterKey)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		defer res.Body.Close()
		if body, _ := io.ReadAll(io.LimitReader(res.Body, 64)); res.StatusCode == http.StatusServiceUnavailable &&
			strings.TrimSpace(string(body)) == notConnected {
			return nil, errNotConnected
		}
		if res.StatusCode == http.StatusConflict {
			return nil, errConflict
		}
		return nil, errors.New("adapter status " + res.Status)
	}
	return res, nil
}
