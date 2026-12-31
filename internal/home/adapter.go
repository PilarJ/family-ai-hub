package home

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"familyhub/internal/i18n"
)

const maxValueBytes = 1024

type AdapterConfig struct {
	Key string // shared with the Hub
	// Live is asked on every request, so a change takes effect without a
	// restart. The url is an API root, e.g. http://homeassistant.local:8123;
	// an empty url or token means not connected.
	Live func() (haURL, haToken string, entities []Entity)
	// Store, when set, lets the Hub hand over, test and remove the connection.
	Store ConnectionStore
}

// notConnected is the body of the 503 answer while Home Assistant is not set up.
const notConnected = "not connected"

// NewAdapter serves GET /entities and GET /entities/{alias} for the configured
// aliases only. It never forwards a path or a parameter of the caller to Home Assistant.
func NewAdapter(cfg AdapterConfig) (http.Handler, error) {
	live := cfg.Live
	if live == nil {
		return nil, errors.New(i18n.T("chybí nastavení adaptéru"))
	}
	if cfg.Key == "" {
		return nil, errors.New(i18n.T("chybí klíč adaptéru"))
	}
	client := &http.Client{
		Timeout:       4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	want := sha256.Sum256([]byte("Bearer " + cfg.Key))
	authorized := func(r *http.Request) bool {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		return subtle.ConstantTimeCompare(got[:], want[:]) == 1
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	// guard authenticates the Hub and, for reads, requires a connection.
	guard := func(h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !authorized(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			h(w, r)
		}
	}
	connected := func(h func(w http.ResponseWriter, r *http.Request, base, token string, entities []Entity)) http.HandlerFunc {
		return guard(func(w http.ResponseWriter, r *http.Request) {
			base, token, entities := live()
			if base == "" || token == "" {
				http.Error(w, notConnected, http.StatusServiceUnavailable)
				return
			}
			h(w, r, base, token, entities)
		})
	}
	current := func() (string, string) {
		u, token, _ := live()
		return u, token
	}
	if cfg.Store != nil {
		// Read afresh: a connection saved a moment ago is tested as it is.
		current = stored(cfg.Store)
		connectionRoutes(mux, guard, client, cfg.Store)
	}
	mux.HandleFunc("POST /v1/test", guard(testHandler(client, current)))
	mux.HandleFunc("GET /v1/entities", connected(catalogHandler(client)))
	mux.HandleFunc("GET /v1/push", connected(pushServices(client)))
	mux.HandleFunc("POST /v1/push", connected(push(client)))
	mux.HandleFunc("GET /entities", connected(func(w http.ResponseWriter, r *http.Request, base, token string, entities []Entity) {
		list, err := readEntities(r.Context(), client, base, token, entities)
		if err != nil {
			// Polled every few seconds: the Hub logs the outage once.
			slog.Debug("home assistant read failed", "err", failure(err))
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, list)
	}))
	mux.HandleFunc("GET /entities/{alias}", connected(func(w http.ResponseWriter, r *http.Request, base, token string, entities []Entity) {
		i := slices.IndexFunc(entities, func(e Entity) bool { return e.Alias == r.PathValue("alias") })
		if i < 0 {
			http.NotFound(w, r)
			return
		}
		e := entities[i]
		res, err := readEntity(r.Context(), client, base, token, e)
		if err != nil {
			slog.Warn("home assistant read failed", "alias", e.Alias, "err", failure(err))
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		writeJSON(w, res)
	}))
	return mux, nil
}

type statusError int

func (e statusError) Error() string { return "status " + strconv.Itoa(int(e)) }

// failure is all the log says about a call of the other side: the text of an
// error may repeat an address or a header it sent.
func failure(err error) string {
	var status statusError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.As(err, &status):
		return status.Error()
	case errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	default:
		return "no valid answer"
	}
}

func haGet(ctx context.Context, client *http.Client, url, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, statusError(res.StatusCode) // the words may repeat what was sent
	}
	return res, nil
}

func readEntity(ctx context.Context, client *http.Client, base, token string, e Entity) (reading, error) {
	res, err := haGet(ctx, client, base+"/api/states/"+e.EntityID, token)
	if err != nil {
		return reading{}, err
	}
	defer res.Body.Close()
	var s haState
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&s); err != nil {
		return reading{}, err
	}
	return toReading(s, e)
}

// readEntities asks Home Assistant for all states once and keeps the configured
// ones. Entities without a usable value are left out.
func readEntities(ctx context.Context, client *http.Client, base, token string, entities []Entity) ([]reading, error) {
	out := []reading{}
	err := eachState(ctx, client, base, token, func(s haState) {
		for _, e := range entities {
			if e.EntityID != s.EntityID {
				continue
			}
			if r, err := toReading(s, e); err == nil {
				out = append(out, r)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// eachState reads all states item by item, so a large installation is never
// held in memory at once.
func eachState(ctx context.Context, client *http.Client, base, token string, f func(haState)) error {
	res, err := haGet(ctx, client, base+"/api/states", token)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<25))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return errors.New("states are not a list")
	}
	for dec.More() {
		var s haState
		if err := dec.Decode(&s); err != nil {
			return err
		}
		f(s)
	}
	return nil
}

func toReading(s haState, e Entity) (reading, error) {
	// Not a measurement: the Hub keeps the last real value and marks it stale.
	if s.State == "" || s.State == "unavailable" || s.State == "unknown" {
		return reading{}, errors.New("entity has no value")
	}
	// last_reported moves even when the value stays the same.
	at := s.LastReported
	if at.IsZero() {
		at = s.LastUpdated
	}
	if at.IsZero() || len(s.State) > maxValueBytes || !utf8.ValidString(s.State) {
		return reading{}, errors.New("unusable state")
	}
	unit, _ := s.Attributes["unit_of_measurement"].(string)
	if len(unit) > 32 {
		unit = ""
	}
	r := reading{Alias: e.Alias, Source: e.source(), Value: s.State, Unit: unit, MeasuredAt: at.UTC()}
	if v, ok := s.Attributes[e.Attribute]; ok && e.Attribute != "" {
		if raw, err := json.Marshal(v); err == nil && len(raw) <= maxSeriesBytes {
			r.Series = raw
		}
	}
	return r, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
