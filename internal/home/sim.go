package home

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

type haState struct {
	EntityID     string         `json:"entity_id"`
	State        string         `json:"state"`
	Attributes   map[string]any `json:"attributes"`
	LastUpdated  time.Time      `json:"last_updated"`
	LastReported time.Time      `json:"last_reported"`
}

type simValue struct {
	value, unit string
	at          time.Time // zero = measured now
}

// Sim is a fake Home Assistant REST API with fictional data.
type Sim struct {
	phones []string // notify services
	pushed []map[string]any
	token  string
	mux    *http.ServeMux

	mu     sync.Mutex
	down   bool
	values map[string]simValue

	configDir    string
	ignoreReload bool
	loaded       simLoaded
	broken       map[string]bool
	removed      map[string]string // entity id -> automation id
}

func NewSim(token string) *Sim {
	s := &Sim{token: token, phones: []string{"mobile_app_demo_telefon", "mobile_app_demo_tablet"}, mux: http.NewServeMux(), values: map[string]simValue{
		"sensor.demo_battery_soc":         {value: "76", unit: "%"},
		"sensor.demo_house_power":         {value: "1240", unit: "W"},
		"sensor.demo_outdoor_temperature": {value: "3.5", unit: "°C"},
		"switch.demo_bojler":              {value: "off"},
		"binary_sensor.demo_front_door":   {value: "off"},
	}}
	s.mux.HandleFunc("GET /api/{$}", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]string{"message": "API running."})
	})
	s.mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"state": "RUNNING", "safe_mode": false, "recovery_mode": false, "version": "sim"})
	})
	s.mux.HandleFunc("GET /api/states", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		var list []haState
		for id := range s.values {
			list = append(list, s.state(id))
		}
		list = append(list, s.loadedStates()...)
		for entityID, id := range s.removed {
			attr := map[string]any{"restored": true}
			if id != "" {
				attr["id"] = id
			}
			list = append(list, haState{EntityID: entityID, State: "unavailable", Attributes: attr})
		}
		slices.SortFunc(list, func(a, b haState) int { return strings.Compare(a.EntityID, b.EntityID) })
		writeJSON(w, list)
	})
	s.mux.HandleFunc("GET /api/states/{id}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		id := r.PathValue("id")
		if _, ok := s.values[id]; !ok {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]string{"message": "Entity not found."})
			return
		}
		writeJSON(w, s.state(id))
	})
	s.mux.HandleFunc("POST /api/config/core/check_config", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"result": "valid", "errors": nil, "warnings": nil})
	})
	s.mux.HandleFunc("GET /api/services", func(w http.ResponseWriter, _ *http.Request) {
		var list []map[string]any
		for _, d := range []string{"automation", "script", "scene", "template"} {
			list = append(list, map[string]any{"domain": d, "services": map[string]any{"reload": map[string]any{}}})
		}
		phones := map[string]any{}
		for _, name := range s.phones {
			phones[name] = map[string]any{}
		}
		list = append(list, map[string]any{"domain": "notify", "services": phones})
		writeJSON(w, list)
	})
	s.mux.HandleFunc("POST /api/services/notify/{service}", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil || !slices.Contains(s.phones, r.PathValue("service")) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		body["service"] = r.PathValue("service")
		s.mu.Lock()
		s.pushed = append(s.pushed, body)
		s.mu.Unlock()
		writeJSON(w, []any{})
	})
	for _, d := range []string{"automation", "script", "scene", "template"} {
		s.mux.HandleFunc("POST /api/services/"+d+"/reload", func(w http.ResponseWriter, _ *http.Request) {
			s.reload()
			writeJSON(w, []any{})
		})
	}
	return s
}

func (s *Sim) state(id string) haState {
	v := s.values[id]
	if v.at.IsZero() {
		v.at = time.Now()
	}
	attr := map[string]any{}
	if v.unit != "" {
		attr["unit_of_measurement"] = v.unit
	}
	return haState{EntityID: id, State: v.value, Attributes: attr, LastUpdated: v.at.UTC(), LastReported: v.at.UTC()}
}

// SetState overrides one entity; a zero time means "always fresh".
func (s *Sim) SetState(id, value, unit string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[id] = simValue{value, unit, at}
}

// Pushed returns the notifications sent to the simulated phones.
func (s *Sim) Pushed() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.pushed)
}

// SetDown simulates an unreachable instance.
func (s *Sim) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

func (s *Sim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	down := s.down
	s.mu.Unlock()
	switch {
	case down:
		http.Error(w, "down", http.StatusServiceUnavailable)
	case r.URL.Path == "/api/websocket":
		s.websocket(w, r) // authenticates inside the protocol
	case subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.token)) != 1:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	default:
		s.mux.ServeHTTP(w, r)
	}
}
