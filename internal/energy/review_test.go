package energy_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5/pgxpool"
)

// S36: what a shared device is told depends only on reservations shared with it.
func TestPrivateReservationDoesNotMoveThePanel(t *testing.T) {
	w, _ := setup(t)
	w.Publish("panel", domain.ModEnergy)
	w.Publish("panel", domain.ModTodo)
	ask := args{"appliances": []string{"pračka"}, "deadline": "23:00"}
	panel := func() string {
		rec := famtest.Do[energy.Recommendation](w, "panel", "energy_recommendation", ask)
		if !rec.Available {
			return "none"
		}
		return clock(*rec.Start)
	}
	famtest.Do[energy.Reminder](w, "adam", "energy_remind", ask)
	if got := panel(); got != "21:00" {
		t.Fatal("a private reservation moved the panel to", got)
	}
	// The appliance is taken all the same; who cannot see why is told only that.
	a := famtest.Do[energy.Advice](w, "bara", "energy_plan", args{"appliances": []string{"pračka"}, "deadline": "22:00"})
	if clock(a.Nearest.Start) != "19:00" {
		t.Fatalf("%+v", a.Nearest)
	}
	_, err := famtest.Try[energy.Reminder](w, "bara", "energy_remind",
		args{"appliances": []string{"pračka"}, "start": "2026-12-30T21:00:00+01:00"})
	refusedAs(t, err, domain.ErrStateConflict)
	if strings.Contains(err.Error(), "Spustit") || strings.Contains(err.Error(), "Adam") {
		t.Fatal(err)
	}
	// A reservation the family shares does count.
	famtest.Do[energy.Reminder](w, "bara", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00",
		"start": "2026-12-30T19:00:00+01:00", "space": "family"})
	rec := famtest.Do[energy.Recommendation](w, "panel", "energy_recommendation", args{"appliances": []string{"pračka"}, "deadline": "20:00"})
	if rec.Available {
		t.Fatalf("the shared 19:00 run is ignored: %+v", rec)
	}
}

// S37: two confirmations of one window at once make one reservation.
func TestConcurrentConfirmations(t *testing.T) {
	w, _ := setup(t)
	// Reservations can be read but not written until both requests had time to
	// read them.
	hold, err := w.Pool.Begin(ctx)
	w.Must(err)
	_, err = hold.Exec(ctx, `LOCK TABLE energy_runs IN SHARE MODE`)
	w.Must(err)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, who := range []string{"adam", "bara"} {
		wg.Go(func() {
			raw, _ := json.Marshal(args{"appliances": []string{"pračka"}, "start": "2026-12-30T21:00:00+01:00", "request_id": who})
			_, errs[i] = w.Runner.Do(ctx, w.IDs[who], "energy_remind", raw)
		})
	}
	// Both are under way once somebody waits.
	waitForLock(t, w, nil)
	w.Must(hold.Rollback(ctx))
	wg.Wait()
	var runs int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM energy_runs`).Scan(&runs))
	if runs != 1 || (errs[0] == nil) == (errs[1] == nil) {
		t.Fatal(runs, errs)
	}
	for _, err := range errs {
		if err != nil {
			refusedAs(t, err, domain.ErrStateConflict)
		}
	}
}

// S38: a computation neither writes the cache nor needs a second connection.
func TestComputationUsesItsOneConnection(t *testing.T) {
	w := famtest.New(t, catalog)
	cfg := w.Pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	w.Must(err)
	t.Cleanup(one.Close)
	w.Pool, w.Runner.Pool = one, one
	h := connect(t, w)
	evening(h)
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"config": config(nil)})
	appliance(w, "pračka", "L1", 60, 2)
	plan := func() {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_, err := w.Runner.Do(short, w.IDs["adam"], "energy_plan", json.RawMessage(`{"appliances":["pračka"]}`))
		if err != nil || short.Err() != nil {
			t.Fatal("plan waited for a connection:", err, short.Err())
		}
	}
	plan()
	var stored int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM home_states`).Scan(&stored))
	if stored != 0 {
		t.Fatal("the computation wrote the cache")
	}
	h.down.Store(true) // the stored value is read instead
	plan()
}

// S39: the second 02:15 of the autumn night stays the second one.
func TestReminderInTheRepeatedHour(t *testing.T) {
	w, _ := setup(t)
	w.SetClock("2027-10-30 20:00")
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind",
		args{"appliances": []string{"pračka"}, "start": "2027-10-31T02:15:00+01:00"})
	var due time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT due_at FROM todos WHERE object_id=$1`, r.TodoID).Scan(&due))
	if !due.Equal(time.Date(2027, 10, 31, 1, 15, 0, 0, time.UTC)) {
		t.Fatal("due", due.UTC())
	}
}

// S36, second wave: a device that may not read the tasks, or a household with
// tasks off, learns nothing from them.
func TestPanelWithoutTaskRightIgnoresReservations(t *testing.T) {
	for name, deny := range map[string]func(*famtest.World){
		"tools": func(w *famtest.World) {
			tools := []string{"energy_recommendation", "energy_appliance_list"}
			_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["panel"].Principal.ID, tools)
			w.Must(err)
			w.IDs["panel"].Principal.AllowedTools = tools
		},
		"module": func(w *famtest.World) {
			w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, false))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := setup(t)
			w.Publish("panel", domain.ModEnergy)
			w.Publish("panel", domain.ModTodo)
			ask := args{"appliances": []string{"pračka"}, "deadline": "23:00"}
			famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00", "space": "family"})
			deny(w)
			rec := famtest.Do[energy.Recommendation](w, "panel", "energy_recommendation", ask)
			if !rec.Available || clock(*rec.Start) != "21:00" {
				t.Fatalf("%+v", rec)
			}
		})
	}
}

// E8: series that begin only tomorrow cover nothing of today, and the outlook,
// the recommendation and the line for the digest say so.
func TestSeriesFromTomorrowAreIncomplete(t *testing.T) {
	w, h := setup(t)
	w.Publish("panel", domain.ModEnergy)
	var tomorrow []any
	from := time.Date(2026, 12, 31, 0, 0, 0, 0, famtest.Prague)
	for i := range 48 {
		tomorrow = append(tomorrow, map[string]any{"start": from.Add(time.Duration(i) * time.Hour).Format(time.RFC3339), "value": 1})
	}
	for _, c := range []struct{ alias, unit, missing string }{
		{"buy", "CZK/kWh", "nákupní ceny na zbytek dne chybí"},
		{"forecast", "kW", "předpověď FVE na zbytek dne chybí"},
		{"sell", "CZK/kWh", "výkupní ceny na zbytek dne chybí"},
	} {
		evening(h)
		h.set(c.alias, state{value: "1", unit: c.unit, series: tomorrow})
		s := famtest.Do[energy.Status](w, "adam", "energy_status", args{})
		if !s.Incomplete || !strings.Contains(strings.Join(s.Missing, ";"), c.missing) {
			t.Errorf("%s: status %+v", c.alias, s)
		}
		if c.alias == "sell" {
			continue
		}
		rec := famtest.Do[energy.Recommendation](w, "panel", "energy_recommendation", args{"appliances": []string{"pračka"}})
		if rec.Data == "complete" {
			t.Errorf("%s: recommendation %+v", c.alias, rec)
		}
		err := w.Runner.System(ctx, func(call *ops.Call) error {
			_, incomplete, err := energy.SharedOutlook(ctx, call.As(w.IDs["panel"]))
			if !incomplete {
				t.Errorf("%s: the shared line claims to be whole", c.alias)
			}
			return err
		})
		w.Must(err)
	}
}
