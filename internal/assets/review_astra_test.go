package assets_test

import (
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/notify"
	"slices"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Z2: the open task says what completing it will record.
func TestChangedPlanRewritesItsOpenTask(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "work": "kontrola brzd", "next_date": "2027-01-20"})
	open := todos(w)
	if len(open) != 1 || open[0].Title != "kontrola brzd – Modrá Octavia" || open[0].DueDate.String() != "2027-01-20" {
		t.Fatalf("task: %+v", open)
	}
	if r := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": open[0].ID}).Reminder; r.At == nil || !r.At.Equal(famtest.Local(t, "2027-01-20 09:00")) {
		t.Errorf("reminder: %+v", r)
	}
	famtest.Do[any](w, "bara", "todo_complete", args{"id": open[0].ID})
	if l := last(w, blue.ID, "kontrola brzd"); l.Record == nil || l.Record.TodoID != open[0].ID {
		t.Fatalf("record: %+v", l)
	}
}

// Z2: a plan that was switched off stays off.
func TestOldTaskDoesNotReviveASwitchedOffPlan(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "active": false})
	task := todos(w)[0]
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task.ID})
	if got := getPlan(w, p.ID); got.Active || logCount(w) != 1 {
		t.Fatalf("revived: %d %+v", logCount(w), got)
	}
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task.ID})
	if got := getPlan(w, p.ID); got.Active || got.TodoID != task.ID {
		t.Fatalf("revived by reopening: %+v", got)
	}
}

func complete(w *famtest.World, id string) {
	w.T.Helper()
	famtest.Do[any](w, "adam", "todo_complete", args{"id": id})
}

// records are the works the log shows.
func records(w *famtest.World) (out []string) {
	w.T.Helper()
	for _, l := range famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items {
		out = append(out, l.Work)
	}
	slices.Sort(out)
	return out
}

func titles(w *famtest.World) (out []string) {
	w.T.Helper()
	for _, t := range todos(w) {
		out = append(out, t.Title)
	}
	slices.Sort(out)
	return out
}

func oil(w *famtest.World) (assets.Asset, assets.Plan, string) {
	w.T.Helper()
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	return blue, p, todos(w)[0].ID
}

func rename(w *famtest.World, plan, work string) {
	w.T.Helper()
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": plan, "work": work})
}

// Z17: the log records what the completed task said, whatever happened to the
// plan between.
func TestLogRecordsWhatTheTaskSaid(t *testing.T) {
	const brakes = "kontrola brzd – Modrá Octavia"
	for _, closing := range []string{"todo_skip", "todo_cancel"} {
		t.Run(closing+", renamed, reopened", func(t *testing.T) {
			w := famtest.New(t, catalog)
			_, p, task := oil(w)
			famtest.Do[any](w, "adam", closing, args{"id": task})
			rename(w, p.ID, "kontrola brzd")
			if got := titles(w); !slices.Equal(got, []string{brakes}) {
				t.Fatalf("the new work has no task: %v", got)
			}
			famtest.Do[any](w, "adam", "todo_reopen", args{"id": task})
			complete(w, task)
			if got := records(w); !slices.Equal(got, []string{"výměna oleje"}) {
				t.Fatalf("log: %v", got)
			}
			if got := getPlan(w, p.ID); got.State.BaseOn != nil || !slices.Equal(titles(w), []string{brakes}) {
				t.Fatalf("brakes counted as done: %+v %v", got.State, titles(w))
			}
		})
	}
	t.Run("done, renamed, reopened, done", func(t *testing.T) {
		w := famtest.New(t, catalog)
		_, p, task := oil(w)
		complete(w, task)
		rename(w, p.ID, "kontrola brzd")
		famtest.Do[any](w, "adam", "todo_reopen", args{"id": task})
		job(w)
		if got := titles(w); !slices.Equal(got, []string{brakes, "výměna oleje – Modrá Octavia"}) || logCount(w) != 0 {
			t.Fatalf("after reopening: %v", got)
		}
		complete(w, task)
		if got := records(w); !slices.Equal(got, []string{"výměna oleje"}) || getPlan(w, p.ID).State.BaseOn != nil {
			t.Fatalf("log: %v", got)
		}
	})
	t.Run("done, switched off, reopened, done", func(t *testing.T) {
		w := famtest.New(t, catalog)
		_, p, task := oil(w)
		complete(w, task)
		famtest.Do[any](w, "adam", "maintenance_plan_update", args{"id": p.ID, "active": false})
		famtest.Do[any](w, "adam", "todo_reopen", args{"id": task})
		complete(w, task)
		if got := getPlan(w, p.ID); got.Active || !slices.Equal(records(w), []string{"výměna oleje"}) {
			t.Fatalf("revived: %+v", got)
		}
	})
	t.Run("task renamed by hand", func(t *testing.T) {
		w := famtest.New(t, catalog)
		_, p, task := oil(w)
		famtest.Do[any](w, "adam", "todo_update", args{"id": task, "version": 1, "title": "umýt auto"})
		complete(w, task)
		if got := records(w); !slices.Equal(got, []string{"umýt auto"}) || getPlan(w, p.ID).State.BaseOn != nil {
			t.Fatalf("log: %v", got)
		}
		if got := titles(w); !slices.Equal(got, []string{"výměna oleje – Modrá Octavia"}) {
			t.Fatalf("the work of the plan is not asked again: %v", got)
		}
	})
	t.Run("asset renamed and made sensitive", func(t *testing.T) {
		w := famtest.New(t, catalog)
		blue, _, task := oil(w)
		famtest.Do[any](w, "adam", "asset_update", args{"id": blue.ID, "name": "Octavia 2", "quiet": true})
		if got := todos(w)[0]; got.Title != "výměna oleje – Octavia 2" || !got.Quiet {
			t.Fatalf("task: %+v", got)
		}
		complete(w, task)
		if got := records(w); !slices.Equal(got, []string{"výměna oleje"}) {
			t.Fatalf("log: %v", got)
		}
	})
}

// Z18: the first condition reached decides the day, at creation and after.
func TestReachedCounterKeepsTheTaskForToday(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "olej", "next_date": "2027-03-01", "next_km": 10000, "lead_days": 90})
	if got := todos(w)[0].DueDate.String(); got != "2027-03-01" {
		t.Fatalf("by the date: %s", got)
	}
	// The counter comes first.
	famtest.Do[any](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 10100})
	if got := todos(w)[0].DueDate.String(); got != "2026-12-30" {
		t.Fatalf("the counter is reached: %s", got)
	}
	famtest.Do[any](w, "adam", "maintenance_plan_update", args{"id": p.ID, "next_date": "2027-06-01"})
	if got := todos(w)[0].DueDate.String(); got != "2026-12-30" {
		t.Fatalf("moved past the counter: %s", got)
	}
}

func TestCorrectedRecordMovesTheOpenTask(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "filtr", "next_date": "2026-12-30", "every_days": 10, "lead_days": 30})
	complete(w, todos(w)[0].ID)
	log := famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items[0]
	if got := todos(w)[0].DueDate.String(); got != "2027-01-09" {
		t.Fatalf("next: %s", got)
	}
	famtest.Do[any](w, "adam", "service_log_update", args{"id": log.ID, "done_on": "2026-12-25"})
	if got := todos(w)[0].DueDate.String(); got != "2027-01-04" {
		t.Fatalf("after the correction: %s", got)
	}
}

// Z35: the clock of a real Hub has seconds; an outage must not cost the task
// nor its reminder: told late on the day, shown as missed two days after.
func TestTaskAfterAnOutageWithSeconds(t *testing.T) {
	for _, c := range []struct{ at, state string }{{"2027-02-10 10:00", "sent"}, {"2027-02-12 10:00", "missed"}} {
		at := c.at
		t.Run(at, func(t *testing.T) {
			w := famtest.New(t, catalog)
			blue, _ := cars(w)
			plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2027-02-10", "lead_days": 3})
			w.SetClock(at)
			w.Advance(12345 * time.Millisecond)
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			var sent, missed int
			w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE state='sent'), count(*) FILTER (WHERE state='missed')
				FROM notices WHERE kind='todo' AND principal_id=$1`, w.IDs["adam"].Principal.ID).Scan(&sent, &missed))
			if got := map[string]int{"sent": sent, "missed": missed}; len(todos(w)) != 1 || got[c.state] != 1 || sent+missed != 1 {
				t.Errorf("%d tasks, %d reminders sent, %d missed", len(todos(w)), sent, missed)
			}
		})
	}
}

// Z36: a term that was met is not asked for again when the interval changes.
func TestMetTermIsNotReusedByANewInterval(t *testing.T) {
	w := famtest.New(t, catalog)
	_, p, task := oil(w)
	complete(w, task)
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "every_months": 6})
	if got := getPlan(w, p.ID).State.DueOn.String(); got != "2027-06-30" || len(todos(w)) != 0 {
		t.Fatalf("next %s, tasks %v", got, titles(w))
	}
}

// Z37: a price added to a record leaves a term named since alone.
func TestPriceOnARecordKeepsTheNamedTerm(t *testing.T) {
	w := famtest.New(t, catalog)
	_, p, task := oil(w)
	complete(w, task)
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "next_date": "2027-01-20"})
	log := famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items[0]
	famtest.Do[any](w, "adam", "service_log_update", args{"id": log.ID, "amount": 2500, "currency": "CZK"})
	famtest.Do[any](w, "adam", "service_log_update", args{"id": log.ID, "done_on": "2026-12-29"})
	if got := getPlan(w, p.ID).State.DueOn.String(); got != "2027-01-20" {
		t.Fatalf("next: %s", got)
	}
}

// Z38: the record a new plan found is corrected like any other.
func TestCorrectedRecordFoundByANewPlan(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	log := logIt(w, "adam", args{"asset": blue.ID, "work": "výměna filtru", "done_on": "2026-12-20"}).Record
	p := plan(w, args{"asset": blue.ID, "work": "výměna filtru", "every_days": 30, "lead_days": 30})
	famtest.Do[any](w, "adam", "service_log_update", args{"id": log.ID, "done_on": "2026-12-10"})
	got := getPlan(w, p.ID)
	if got.State.DueOn.String() != "2027-01-09" || todos(w)[0].DueDate.String() != "2027-01-09" {
		t.Fatalf("next %s, task %s", got.State.DueOn, todos(w)[0].DueDate)
	}
}

// A task put aside and taken back after the term moved: one task, on that term.
func TestReopenedTaskDoesNotStandBesideTheNewOne(t *testing.T) {
	w := famtest.New(t, catalog)
	_, p, task := oil(w)
	famtest.Do[any](w, "adam", "todo_cancel", args{"id": task})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "every_months": 6, "next_date": "2026-12-30"})
	w.Refused("adam", "todo_reopen", args{"id": task}, domain.ErrStateConflict)
	if len(todos(w)) != 1 {
		t.Fatalf("%v", titles(w))
	}
}

// Other fixed dates do not bring back the season that was just done.
func TestNewFixedDatesDoNotRepeatTheSeason(t *testing.T) {
	for _, c := range []struct{ name, done, want string }{
		{"spring on time", "2027-04-01", "2027-11-15"},
		{"spring early", "2027-03-10", "2027-11-15"},
		{"spring late", "2027-05-05", "2027-11-15"},
		{"autumn on time", "2027-11-01", "2028-04-15"},
		{"autumn early", "2027-10-05", "2028-04-15"},
		{"autumn late", "2027-12-10", "2028-04-15"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			blue, _ := cars(w)
			dates := []string{"04-01", "11-01"}
			p := plan(w, args{"asset": blue.ID, "work": "přezutí", "fixed_dates": dates, "lead_days": 40})
			if c.name[0] == 'a' {
				w.SetClock("2027-04-01 10:00")
				logIt(w, "adam", args{"asset": blue.ID, "work": "přezutí"})
			}
			w.SetClock(c.done + " 10:00")
			logIt(w, "adam", args{"asset": blue.ID, "work": "přezutí"})
			famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "fixed_dates": []string{"04-15", "11-15"}})
			if got := getPlan(w, p.ID).State.DueOn.String(); got != c.want {
				t.Fatalf("next: %s", got)
			}
		})
	}
}

// A counter that brought the task forward turns out to be a typo, on the
// odometer or on a record: the task goes back. A day somebody chose stays.
func TestMistakenCounterGivesTheDayBack(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "olej", "next_date": "2027-03-01", "next_km": 10000, "lead_days": 90})
	read := func(v int) {
		famtest.Do[any](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": v})
		w.Advance(time.Second)
	}
	day := func() string { return todos(w)[0].DueDate.String() }
	read(10100)
	if got := day(); got != "2026-12-30" {
		t.Fatalf("reached: %s", got)
	}
	read(9000)
	if got := day(); got != "2027-03-01" {
		t.Fatalf("after the correction: %s", got)
	}
	log := logIt(w, "adam", args{"asset": blue.ID, "work": "stěrače", "odometer": 10200}).Record
	if got := day(); got != "2026-12-30" {
		t.Fatalf("reached by a record: %s", got)
	}
	famtest.Do[any](w, "adam", "service_log_update", args{"id": log.ID, "odometer": 9100})
	if got := day(); got != "2027-03-01" {
		t.Fatalf("after correcting the record: %s", got)
	}
	s := todos(w)[0]
	famtest.Do[any](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "due": "2027-02-01"})
	read(10300)
	read(9200)
	if got := day(); got != "2027-02-01" {
		t.Fatalf("chosen by a person: %s", got)
	}
}
