package energy_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/home"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), notify.Ops(), todo.Ops(), energy.Ops())
)

type args = famtest.Args

type state struct {
	value, unit string
	series      any
	age         time.Duration
}

// house is a made-up Home Assistant behind the real adapter and service.
type house struct {
	down   atomic.Bool
	onRead atomic.Pointer[func(alias string)]
	mu     sync.Mutex
	states map[string]state // by alias
	// public is the service of the public process: no adapter, only the database.
	public func(entities func([]home.Entity) []home.Entity) *home.Service
}

func (h *house) set(alias string, s state) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.states[alias] = s
}

func connect(t *testing.T, w *famtest.World) *house {
	h := &house{states: map[string]state{}}
	ha := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if h.down.Load() {
			http.Error(rw, "down", http.StatusInternalServerError)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		entity := func(alias string, s state) map[string]any {
			attributes := map[string]any{"unit_of_measurement": s.unit, "secret": "never"}
			if s.series != nil {
				attributes["list"] = s.series
			}
			return map[string]any{"entity_id": "sensor." + alias, "state": s.value,
				"attributes": attributes, "last_reported": time.Now().Add(-s.age)}
		}
		if r.URL.Path == "/api/states" {
			all := []any{}
			for alias, s := range h.states {
				all = append(all, entity(alias, s))
			}
			_ = json.NewEncoder(rw).Encode(all)
			return
		}
		alias := strings.TrimPrefix(r.URL.Path, "/api/states/sensor.")
		if f := h.onRead.Load(); f != nil {
			h.mu.Unlock()
			(*f)(alias)
			h.mu.Lock()
		}
		s, ok := h.states[alias]
		if !ok {
			http.NotFound(rw, r)
			return
		}
		_ = json.NewEncoder(rw).Encode(entity(alias, s))
	}))
	t.Cleanup(ha.Close)
	var entities []home.Entity
	for _, alias := range []string{"load", "soc", "forecast", "buy", "sell", "l1", "l2", "l3"} {
		entities = append(entities, home.Entity{Alias: alias, EntityID: "sensor." + alias, Label: alias,
			Attribute: "list", StaleAfter: home.Duration(time.Hour)})
	}
	adapter, err := home.NewAdapter(home.AdapterConfig{Key: "k", Live: func() (string, string, []home.Entity) { return ha.URL, "t", entities }})
	w.Must(err)
	server := httptest.NewServer(adapter)
	t.Cleanup(server.Close)
	w.Runner.Home = home.NewService(home.ServiceConfig{Pool: w.Pool, AdapterURL: server.URL, AdapterKey: "k",
		Live: func() []home.Entity { return entities }})
	h.public = func(change func([]home.Entity) []home.Entity) *home.Service {
		return home.NewService(home.ServiceConfig{Pool: w.Pool, Live: func() []home.Entity {
			if change == nil {
				return entities
			}
			return change(slices.Clone(entities))
		}})
	}

	var space string
	w.Must(w.Pool.QueryRow(ctx, `INSERT INTO spaces(kind,slug,name) VALUES('home','home','home') RETURNING id`).Scan(&space))
	_, err = w.Pool.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`, space, w.IDs["adam"].Principal.ID)
	w.Must(err)
	w.IDs["adam"].Access = append(w.IDs["adam"].Access,
		domain.Access{Space: domain.Space{ID: space, Kind: domain.SpaceHome, Slug: "home"}, Role: domain.RoleHomeAdmin})
	return h
}

// prices are hourly from 19:00 of the test day.
func prices(values ...float64) []any {
	var out []any
	at := time.Date(2026, 12, 30, 19, 0, 0, 0, famtest.Prague)
	for i, v := range values {
		out = append(out, map[string]any{"start": at.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), "value": v})
	}
	return out
}

func evening(h *house) {
	h.set("load", state{value: "500", unit: "W"})
	h.set("soc", state{value: "60", unit: "%"})
	// Up to midnight, so that the whole rest of the day is covered.
	h.set("forecast", state{value: "0", unit: "kW", series: prices(0, 0, 0, 0, 0)})
	h.set("buy", state{value: "1", unit: "CZK/kWh", series: prices(5, 4, 1, 2, 9)})
	h.set("sell", state{value: "1", unit: "EUR/MWh", series: prices(100, 100, 100, 100, 100)})
	for _, p := range []string{"l1", "l2", "l3"} {
		h.set(p, state{value: "1", unit: "kW"})
	}
}

func config(more args) args {
	cfg := args{"phases": 3, "breaker_a": 25, "eur_czk": 25, "distribution_czk_kwh": 1, "fees_czk_kwh": 0, "vat_pct": 21,
		"roles": args{"load_power": args{"alias": "load"}, "battery_soc": args{"alias": "soc"}, "pv_forecast": args{"alias": "forecast"},
			"price_buy": args{"alias": "buy"}, "price_sell": args{"alias": "sell"},
			"load_l1": args{"alias": "l1"}, "load_l2": args{"alias": "l2"}, "load_l3": args{"alias": "l3"}}}
	for k, v := range more {
		cfg[k] = v
	}
	return cfg
}

func appliance(w *famtest.World, name, phase string, minutes int, kw float64) energy.Record {
	return famtest.Do[energy.Record](w, "adam", "energy_appliance_create",
		args{"name": name, "phase": phase, "profile": []args{{"minutes": minutes, "kw": kw}}})
}

func setup(t *testing.T) (*famtest.World, *house) {
	w := famtest.New(t, catalog)
	h := connect(t, w)
	evening(h)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": config(nil)})
	appliance(w, "pračka", "L1", 60, 2)
	return w, h
}

func clock(t time.Time) string { return t.In(famtest.Prague).Format("15:04") }

func TestPlanFromHomeAssistant(t *testing.T) {
	w, h := setup(t)
	s := famtest.Do[energy.Status](w, "adam", "energy_status", args{})
	if s.Incomplete || s.SellNow == nil || *s.SellNow != 2.5 || s.BuyNow == nil || *s.BuyNow != 7.26 {
		t.Fatalf("status %+v", s)
	}
	// (energy + 1 distribution) × 1,21; at 21:00 2 kWh × 2 × 1,21, at 19:00 2 kWh × 6 × 1,21.
	ask := args{"appliances": []string{"Pracka"}, "deadline": "23:00"}
	a := famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
	if !a.Possible || clock(a.Best.Start) != "21:00" || *a.Best.CostCZK != 4.84 || clock(a.Nearest.Start) != "19:00" ||
		*a.SavingCZK != 9.68 || a.Alternative == nil || len(a.Missing) != 0 {
		t.Fatalf("plan %+v best %+v", a, a.Best)
	}
	var n int
	w.Must(w.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM todos)+(SELECT count(*) FROM home_states)`).Scan(&n))
	if n != 0 {
		t.Fatal("planning wrote something")
	}
	w.Refused("adam", "energy_plan", args{"appliances": []string{"myčka"}}, domain.ErrNotFound)
	w.Refused("adam", "energy_plan", args{"appliances": []string{"pračka"}, "deadline": "18:00"}, domain.ErrInvalid)

	// The forecast is gone: an upper estimate, and it says so.
	h.set("forecast", state{value: "unavailable", unit: "kW"})
	a = famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
	if !a.Possible || clock(a.Best.Start) != "21:00" || !strings.Contains(a.CostBasis, "ze sítě") || !strings.Contains(strings.Join(a.Missing, ";"), "Předpověď") {
		t.Fatalf("outage %+v", a)
	}
	// Prices stale: no cost, never zero.
	h.set("buy", state{value: "1", unit: "CZK/kWh", series: prices(5, 4, 1, 2), age: 2 * time.Hour})
	a = famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
	if !a.Possible || a.Best.CostCZK != nil || a.SavingCZK != nil || !strings.Contains(strings.Join(a.Missing, ";"), "zastaralá") {
		t.Fatalf("stale %+v", a)
	}
	// A heavy phase.
	h.set("l1", state{value: "5", unit: "kW"})
	a = famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
	if a.Possible || !strings.Contains(a.Why, "fáze") {
		t.Fatalf("overload %+v", a)
	}
}

func TestReminderAndPlannedRuns(t *testing.T) {
	w, _ := setup(t)
	ask := args{"appliances": []string{"pračka"}, "deadline": "23:00", "request_id": "r1"}
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", ask)
	if clock(r.Window.Start) != "21:00" || r.Visibility != "jen vy" || r.Version == 0 {
		t.Fatalf("%+v", r)
	}
	if again := famtest.Do[energy.Reminder](w, "adam", "energy_remind", ask); again.TodoID != r.TodoID {
		t.Fatal("made twice")
	}
	var due time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT due_at FROM todos WHERE object_id=$1`, r.TodoID).Scan(&due))
	if clock(due) != "21:00" {
		t.Fatal("reminder at", clock(due))
	}
	// The washer is taken from 21:00 to 22:00 now.
	a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"pračka"}, "deadline": "23:00"})
	if clock(a.Best.Start) != "22:00" {
		t.Fatalf("best %v", clock(a.Best.Start))
	}
	w.Refused("adam", "energy_remind", args{"appliances": []string{"pračka"}, "start": r.Window.Start.Format(time.RFC3339)}, domain.ErrStateConflict)
	// The reminder comes at its time, once, and is confirmed.
	w.SetClock("2026-12-30 21:00")
	for range 2 {
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
	}
	if in := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items; len(in) != 1 || in[0].RecordID != r.TodoID {
		t.Fatalf("inbox %+v", in)
	}
	w.SetClock("2026-12-30 19:00")
	// A done task frees the appliance.
	famtest.Do[todo.Todo](w, "adam", "todo_complete", args{"id": r.TodoID})
	a = famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"pračka"}, "deadline": "23:00"})
	if clock(a.Best.Start) != "21:00" {
		t.Fatalf("best %v", clock(a.Best.Start))
	}
}

func TestEnergyRights(t *testing.T) {
	w, _ := setup(t)
	for _, who := range []string{"dite", "panel", "hlas"} {
		w.Refused(who, "energy_status", args{}, domain.ErrForbidden)
		w.Refused(who, "energy_plan", args{"appliances": []string{"pračka"}}, domain.ErrForbidden)
	}
	for _, who := range []string{"bara", "cizi", "dite"} {
		w.Refused(who, "energy_config_set", args{"version": 1, "config": config(nil)}, domain.ErrForbidden)
		w.Refused(who, "energy_config_get", args{}, domain.ErrForbidden)
		w.Refused(who, "energy_appliance_create", args{"name": "x", "profile": []args{{"minutes": 1, "kw": 1}}}, domain.ErrForbidden)
	}
	w.Refused("adam", "energy_config_set", args{"version": 7, "config": config(nil)}, domain.ErrVersionConflict)
	w.Refused("adam", "energy_config_set", args{"config": config(nil)}, domain.ErrVersionConflict)
	w.Refused("adam", "energy_appliance_create", args{"name": "Pračka", "profile": []args{{"minutes": 1, "kw": 1}}}, domain.ErrStateConflict)

	// Without a right to the home nothing measured is told.
	s := famtest.Do[energy.Status](w, "bara", "energy_status", args{})
	if s.BuyNow != nil || !s.Incomplete {
		t.Fatalf("bara sees %+v", s)
	}
	// An outsider does not even learn the appliance exists.
	w.Refused("cizi", "energy_plan", args{"appliances": []string{"pračka"}}, domain.ErrNotFound)

	ask := args{"appliances": []string{"pračka"}, "deadline": "23:00"}
	w.Refused("panel", "energy_recommendation", ask, domain.ErrNotFound)
	w.Publish("panel", domain.ModEnergy)
	res, err := w.Runner.Do(ctx, w.IDs["panel"], "energy_recommendation", json.RawMessage(`{"appliances":["pračka"],"deadline":"23:00"}`))
	w.Must(err)
	raw, err := json.Marshal(res.Data)
	w.Must(err)
	var rec energy.Recommendation
	w.Must(json.Unmarshal(raw, &rec))
	if !rec.Available || clock(*rec.Start) != "21:00" || rec.Data != "complete" || rec.ComputedAt.IsZero() ||
		strings.Contains(string(raw), "cost") {
		t.Fatalf("panel %s", raw)
	}
}

func TestNothingIsAssumed(t *testing.T) {
	w := famtest.New(t, catalog)
	connect(t, w)
	s := famtest.Do[energy.Status](w, "adam", "energy_status", args{})
	if s.Configured || !s.Incomplete || s.BuyNow != nil {
		t.Fatalf("%+v", s)
	}
	appliance(w, "pračka", "", 60, 2)
	a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": []string{"pračka"}})
	if !a.Possible || a.Best.CostCZK != nil || !strings.Contains(strings.Join(a.Missing, ";"), "jistič") {
		t.Fatalf("%+v", a)
	}
	rec := famtest.Do[energy.Recommendation](w, "adam", "energy_recommendation", args{"appliances": []string{"pračka"}})
	if rec.Available || rec.Data != "none" {
		t.Fatalf("%+v", rec)
	}
}

// D16: a list that ends before midnight is told as the part it covers; the
// rest of the day is not zero.
func TestPartOfTheDayIsSaidToBeAPart(t *testing.T) {
	w, h := setup(t)
	get := func() energy.Status { return famtest.Do[energy.Status](w, "adam", "energy_status", args{}) }
	if s := get(); s.Incomplete || s.ForecastKWh == nil || !strings.Contains(s.Outlook, "nejlevnější dnes od 21:00") {
		t.Fatalf("whole day: %+v", s)
	}
	h.set("forecast", state{value: "0", unit: "kW", series: prices(1, 2)}) // 19–21
	h.set("buy", state{value: "1", unit: "CZK/kWh", series: []any{
		map[string]any{"start": "2026-12-30T19:00:00+01:00", "end": "2026-12-30T20:00:00+01:00", "value": 5.0},
		map[string]any{"start": "2026-12-30T22:00:00+01:00", "end": "2026-12-30T23:00:00+01:00", "value": 1.0}}})
	s := get()
	if !s.Incomplete || s.ForecastKWh != nil {
		t.Fatalf("a part taken for the whole: %+v", s)
	}
	for _, want := range []string{"19:00–21:00 asi 3,0 kWh", "v úsecích 19:00–20:00, 22:00–23:00 od 22:00"} {
		if !strings.Contains(s.Outlook, want) {
			t.Errorf("outlook lacks %q: %s", want, s.Outlook)
		}
	}
	if strings.Contains(s.Outlook, "dnes ještě") || strings.Contains(s.Outlook, "nejlevnější dnes") {
		t.Errorf("outlook speaks for the whole day: %s", s.Outlook)
	}
	if missing := strings.Join(s.Missing, ";"); !strings.Contains(missing, "předpověď FVE") || !strings.Contains(missing, "nákupní ceny") {
		t.Errorf("missing: %s", missing)
	}
}
