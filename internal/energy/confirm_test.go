package energy_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// washAndDry is the house of finding Z6: at 16:00, two appliances of 1 kW for an
// hour each, and the hours up to 20:00 cost 1, 9, 8 and 2 Kč.
func washAndDry(t *testing.T) *famtest.World {
	w, _ := dryHouse(t)
	return w
}

func dryHouse(t *testing.T) (*famtest.World, *house) {
	w, h := setup(t)
	w.SetClock("2026-12-30 16:00")
	var series []any
	for i, v := range []float64{1, 9, 8, 2} {
		at := time.Date(2026, 12, 30, 16+i, 0, 0, 0, famtest.Prague)
		series = append(series, map[string]any{"start": at.Format(time.RFC3339), "end": at.Add(time.Hour).Format(time.RFC3339), "value": v})
	}
	h.set("buy", state{value: "1", unit: "CZK/kWh", series: series})
	h.set("forecast", state{value: "unavailable", unit: "kW"}) // all from the grid
	famtest.Do[energy.Stored](w, "adam", "energy_config_set", args{"version": 1, "config": config(args{"distribution_czk_kwh": 0, "vat_pct": 0})})
	for _, r := range famtest.Do[energy.Records](w, "adam", "energy_appliance_list", nil).Items {
		famtest.Do[energy.Record](w, "adam", "energy_appliance_update",
			args{"id": r.ID, "name": "pračka", "phase": "L1", "profile": []args{{"minutes": 60, "kw": 1}}})
	}
	appliance(w, "sušička", "L2", 60, 1)
	return w, h
}

func at16(hhmm string) string { return "2026-12-30T" + hhmm + ":00+01:00" }

// reserved are the runs of the reminder, "name from-to", in their order.
func reserved(w *famtest.World, todoID string) string {
	var out string
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(o.title||' '||to_char(r.starts_at AT TIME ZONE 'Europe/Prague','HH24:MI')||'-'||
		to_char(r.ends_at AT TIME ZONE 'Europe/Prague','HH24:MI'), ', ' ORDER BY r.starts_at, o.title), '')
		FROM energy_runs r JOIN objects o ON o.id=r.appliance_id WHERE r.todo_id=$1 AND r.released=''`, todoID).Scan(&out))
	return out
}

// refusedAs fails on any other error than the one expected.
func refusedAs(t *testing.T, err error, want *domain.Error) {
	t.Helper()
	if err == nil || domain.AsError(err).Code != want.Code {
		t.Fatalf("got %v, want %s", err, want.Code)
	}
}

// waitForLock returns once somebody waits for a lock in this database, or done
// is closed because nobody had to. It never passes by running out of time.
func waitForLock(t *testing.T, w *famtest.World, done <-chan struct{}) {
	t.Helper()
	for range 2000 {
		var waiting bool
		w.Must(w.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database() AND wait_event_type='Lock')`).Scan(&waiting))
		select {
		case <-done:
			return
		default:
		}
		if waiting {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("neither finished nor waiting for a lock")
}

var both = []string{"pračka", "sušička"}

// Z6: what is confirmed is stored exactly as it was shown.
func TestConfirmedPlanIsTheShownOne(t *testing.T) {
	for name, ask := range map[string]args{
		"all starts":      {"appliances": both, "deadline": "20:00", "starts": []string{at16("16:00"), at16("19:00")}},
		"first start":     {"appliances": both, "deadline": "20:00", "start": at16("16:00")},
		"nothing but ask": {"appliances": both, "deadline": "20:00"},
	} {
		t.Run(name, func(t *testing.T) {
			w := washAndDry(t)
			a := famtest.Do[energy.Advice](w, "adam", "energy_plan", args{"appliances": both, "deadline": "20:00"})
			if *a.Best.CostCZK != 3 || clock(a.Best.Runs[0].Start) != "16:00" || clock(a.Best.Runs[1].Start) != "19:00" {
				t.Fatalf("plan %+v", a.Best)
			}
			r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", ask)
			if got := reserved(w, r.TodoID); got != "pračka 16:00-17:00, sušička 19:00-20:00" || *r.Window.CostCZK != 3 {
				t.Fatal(got, *r.Window.CostCZK)
			}
		})
	}
}

// Z6: a plan that no longer holds is refused and nothing is written.
func TestConfirmedPlanThatNoLongerHolds(t *testing.T) {
	w := washAndDry(t)
	famtest.Do[energy.Reminder](w, "adam", "energy_remind",
		args{"appliances": []string{"sušička"}, "deadline": "20:00", "start": at16("19:00")})
	w.Refused("adam", "energy_remind", args{"appliances": both, "deadline": "20:00",
		"starts": []string{at16("16:00"), at16("19:00")}}, domain.ErrStateConflict)
	for _, starts := range [][]string{
		{at16("16:00"), at16("16:30")}, // the dryer before the washer is done
		{at16("18:00"), at16("19:15")}, // past the deadline
	} {
		w.Refused("adam", "energy_remind", args{"appliances": both, "deadline": "20:00", "starts": starts}, domain.ErrStateConflict)
	}
	for _, more := range []args{
		{"starts": []string{at16("16:00")}},
		{"starts": []string{at16("15:00"), at16("19:00")}}, // past
		{"starts": []string{at16("16:05"), at16("19:00")}},
		{"starts": []string{at16("16:00"), at16("18:00")}, "start": at16("17:00")},
	} {
		ask := args{"appliances": both, "deadline": "20:00"}
		for k, v := range more {
			ask[k] = v
		}
		w.Refused("adam", "energy_remind", ask, domain.ErrInvalid)
	}
	var n int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM todos`).Scan(&n))
	if n != 1 {
		t.Fatal("reminders", n)
	}
}

// Z8: the same appliance twice keeps both runs, and they never overlap.
func TestSameApplianceTwice(t *testing.T) {
	w := washAndDry(t)
	twice := []string{"pračka", "pračka"}
	w.Refused("adam", "energy_remind", args{"appliances": twice, "deadline": "20:00",
		"starts": []string{at16("16:00"), at16("16:00")}}, domain.ErrStateConflict)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": twice, "deadline": "20:00",
		"starts": []string{at16("16:00"), at16("19:00")}})
	if got := reserved(w, r.TodoID); got != "pračka 16:00-17:00, pračka 19:00-20:00" {
		t.Fatal(got)
	}
	// Both are taken.
	w.Refused("adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "20:00", "start": at16("19:00")}, domain.ErrStateConflict)
}

// Z7: the reservation follows the term and the state of its task.
func TestReservationFollowsItsTask(t *testing.T) {
	w := washAndDry(t)
	r := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": both, "deadline": "20:00"})
	probes := 0
	free := func(start string) bool {
		t.Helper()
		probes++
		_, err := famtest.Try[energy.Reminder](w, "bara", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00",
			"start": at16(start), "request_id": fmt.Sprint("probe", probes)})
		if err != nil {
			refusedAs(t, err, domain.ErrStateConflict)
			return false
		}
		_, derr := w.Pool.Exec(ctx, `DELETE FROM energy_runs WHERE todo_id<>$1`, r.TodoID)
		w.Must(derr)
		return true
	}
	update := func(due string) todo.Todo {
		t.Helper()
		cur := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": r.TodoID})
		return famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": r.TodoID, "version": cur.Version, "due": due})
	}

	update("2026-12-30T17:00")
	if got := reserved(w, r.TodoID); got != "pračka 17:00-18:00, sušička 20:00-21:00" {
		t.Fatal("moved", got)
	}
	if free("17:00") || !free("16:00") {
		t.Fatal("the washer is taken at another time than the task says")
	}
	// A quarter hour that a run only touches is taken too.
	update("2026-12-30T17:05")
	if free("18:00") {
		t.Fatal("18:00 overlaps the run 17:05-18:05")
	}
	update("2026-12-30T17:00")

	famtest.Do[todo.Todo](w, "adam", "todo_complete", args{"id": r.TodoID})
	if !free("17:00") {
		t.Fatal("done keeps the washer")
	}
	famtest.Do[todo.Todo](w, "adam", "todo_reopen", args{"id": r.TodoID})
	if free("17:00") {
		t.Fatal("reopened lost the washer")
	}
	famtest.Do[todo.Todo](w, "adam", "todo_cancel", args{"id": r.TodoID})
	if !free("17:00") {
		t.Fatal("cancelled keeps the washer")
	}
	famtest.Do[todo.Todo](w, "adam", "todo_reopen", args{"id": r.TodoID})

	// Another task that took the time meanwhile keeps it.
	for _, closing := range []string{"todo_complete", "todo_cancel"} {
		first := famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00", "start": at16("21:00")})
		famtest.Do[todo.Todo](w, "adam", closing, args{"id": first.TodoID})
		second := famtest.Do[energy.Reminder](w, "bara", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00", "start": at16("21:00")})
		famtest.Do[todo.Todo](w, "adam", "todo_reopen", args{"id": first.TodoID})
		if a, b := reserved(w, first.TodoID), reserved(w, second.TodoID); a != "" || b != "pračka 21:00-22:00" {
			t.Fatalf("%s and reopened: %q, the other has %q", closing, a, b)
		}
		famtest.Do[todo.Todo](w, "bara", "todo_cancel", args{"id": second.TodoID})
	}

	// Onto another reservation of the same appliance it does not move.
	famtest.Do[energy.Reminder](w, "adam", "energy_remind", args{"appliances": []string{"pračka"}, "deadline": "23:00", "start": at16("22:00")})
	cur := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": r.TodoID})
	w.Refused("adam", "todo_update", args{"id": r.TodoID, "version": cur.Version, "due": "2026-12-30T21:30"}, domain.ErrStateConflict)
	if got := reserved(w, r.TodoID); got != "pračka 17:00-18:00, sušička 20:00-21:00" {
		t.Fatal("a refused move", got)
	}

	// A term without a time says nothing about when it runs.
	moved := update("2027-01-02")
	if got := reserved(w, r.TodoID); got != "" || !strings.Contains(moved.Hint, "Rezervace spotřebiče") {
		t.Fatal(got, moved.Hint)
	}
}
