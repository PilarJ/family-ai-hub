package assets_test

import (
	"slices"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

func current(w *famtest.World, asset string) float64 {
	w.T.Helper()
	got := famtest.Do[assets.ReadingSaved](w, "adam", "asset_reading_add", args{"asset": asset, "from_home": false})
	if got.Current == nil {
		w.T.Fatal("no reading")
	}
	return got.Current.Value
}

// Z55: a price added to this morning's record leaves the newer odometer the
// newest one, and the service it made due stays due today.
func TestPriceKeepsTheMomentOfTheReading(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	w.SetClock("2026-12-30 08:00")
	wipers := logIt(w, "adam", args{"asset": blue.ID, "work": "stěrače", "odometer": 9900}).Record
	w.SetClock("2026-12-30 10:00")
	famtest.Do[any](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 10100})
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_km": 10000, "next_date": "2027-06-01"})
	w.SetClock("2026-12-30 11:00")
	famtest.Do[any](w, "adam", "service_log_update", args{"id": wipers.ID, "amount": 500, "currency": "CZK"})
	if got := current(w, blue.ID); got != 10100 {
		t.Errorf("odometer now %v", got)
	}
	if got := getPlan(w, p.ID).Condition; got != "due" {
		t.Errorf("oil is %s", got)
	}
	if got := todos(w); len(got) != 1 || got[0].DueDate.String() != "2026-12-30" {
		t.Errorf("tasks: %v", titles(w))
	}
	// A corrected value is still the value of that morning.
	famtest.Do[any](w, "adam", "service_log_update", args{"id": wipers.ID, "odometer": 9950})
	if got := current(w, blue.ID); got != 10100 {
		t.Errorf("after the correction %v", got)
	}
}

// Z56: a plan counts from the last performance of its work also after records
// were corrected.
func TestCorrectedWorkChoosesTheLastPerformanceAnew(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	older := logIt(w, "adam", args{"asset": blue.ID, "work": "výměna filtru", "done_on": "2026-12-10"}).Record
	newer := logIt(w, "adam", args{"asset": blue.ID, "work": "výměna filtru", "done_on": "2026-12-20"}).Record
	p := plan(w, args{"asset": blue.ID, "work": "výměna filtru", "every_days": 30})
	next := func() string { return getPlan(w, p.ID).State.DueOn.String() }
	if next() != "2027-01-19" {
		t.Fatalf("start: %s", next())
	}
	famtest.Do[any](w, "adam", "service_log_update", args{"id": newer.ID, "work": "výměna stěračů"})
	if next() != "2027-01-09" {
		t.Errorf("it was wipers: %s", next())
	}
	famtest.Do[any](w, "adam", "service_log_update", args{"id": newer.ID, "work": "výměna filtru"})
	if next() != "2027-01-19" {
		t.Errorf("it was the filter after all: %s", next())
	}
	// An older record turns out to be the newer one.
	famtest.Do[any](w, "adam", "service_log_update", args{"id": older.ID, "done_on": "2026-12-28"})
	if next() != "2027-01-27" {
		t.Errorf("moved date: %s", next())
	}
}

// Z57: one more yearly date, or another order, does not skip the one waiting.
func TestAddedFixedDateKeepsTheWaitingOne(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "kontrola", "fixed_dates": []string{"04-01", "05-01", "11-01"}})
	w.SetClock("2027-04-01 10:00")
	job(w)
	complete(w, todos(w)[0].ID)
	for _, dates := range [][]string{{"11-01", "05-01", "04-01"}, {"04-01", "05-01", "11-01", "12-01"}} {
		famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "fixed_dates": dates})
		if got := getPlan(w, p.ID).State.DueOn.String(); got != "2027-05-01" {
			t.Errorf("%v: next %s", dates, got)
		}
	}
}

// Z58: a performance stays behind its task and is counted by a plan once.
func TestARecordBelongsToOneTask(t *testing.T) {
	w := famtest.New(t, catalog)
	_, p, first := oil(w)
	complete(w, first)
	log := famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items[0]
	other := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "umýt auto", "about": log.AssetID})
	w.Refused("adam", "service_log_update", args{"id": log.ID, "todo_id": other.ID}, domain.ErrStateConflict)
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": first})
	if got := records(w); len(got) != 0 {
		t.Errorf("reopened task kept its record: %v", got)
	}

	// A record the plan has counted by itself does not fulfil the next term.
	famtest.Do[any](w, "adam", "todo_cancel", args{"id": first})
	saved := logIt(w, "adam", args{"asset": log.AssetID, "work": p.Work})
	if len(saved.OpenTasks) != 0 {
		t.Errorf("offered: %+v", saved.OpenTasks)
	}
	w.SetClock(getPlan(w, p.ID).State.DueOn.String() + " 10:00")
	job(w)
	var next string
	for _, x := range todos(w) {
		if x.Status == todo.Open && x.ID != other.ID {
			next = x.ID
		}
	}
	if next == "" {
		t.Fatalf("no next task: %v", titles(w))
	}
	w.Refused("adam", "service_log_update", args{"id": saved.Record.ID, "todo_id": next}, domain.ErrStateConflict)
}

// Z59: the lead of the task is not the term; a reached counter is due today.
func TestDueWithinDaysMeansTheRealTerm(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "brzdy", "next_date": "2027-03-01", "lead_days": 90})
	famtest.Do[any](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 10100})
	belt := plan(w, args{"asset": blue.ID, "work": "rozvody", "next_km": 10000, "next_date": "2027-06-01"})
	today := w.Clock().In(famtest.Prague).Format("2006-01-02")
	due := famtest.Do[assets.Due](w, "adam", "asset_due", nil)
	if len(due.Services) != 1 || due.Services[0].ID != belt.ID || due.Services[0].Due != today {
		t.Errorf("due in 30 days: %s", due.Text())
	}
	famtest.Do[any](w, "adam", "todo_cancel", args{"id": getPlan(w, belt.ID).TodoID})
	var got []string
	for _, it := range famtest.Do[agenda.Day](w, "adam", "agenda_get", args{"days": 1}).Notices {
		got = append(got, it.Title+" "+it.Date.String())
	}
	if !slices.Equal(got, []string{"rozvody – Modrá Octavia " + today}) {
		t.Errorf("agenda: %v", got)
	}
}

// Z56, the same class: a reopened task brings back the state with the record as
// it reads now, not as it read then.
func TestReopenedTaskCountsFromTheCorrectedRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	older := logIt(w, "adam", args{"asset": blue.ID, "work": "výměna oleje", "done_on": "2026-12-01"}).Record
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "every_months": 1, "lead_days": 10})
	task := todos(w)[0].ID
	complete(w, task)
	famtest.Do[any](w, "adam", "service_log_update", args{"id": older.ID, "done_on": "2026-12-05"})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task})
	if got := getPlan(w, p.ID).State.DueOn.String(); got != "2027-01-05" {
		t.Errorf("next %s", got)
	}
}

// Z57, the same class: a named date that passed with a skipped task does not
// come back with a later change of the yearly dates.
func TestPassedNamedDateStaysPassed(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "přezutí", "fixed_dates": []string{"04-01", "11-01"}, "next_date": "2027-01-10", "lead_days": 20})
	famtest.Do[any](w, "adam", "todo_skip", args{"id": todos(w)[0].ID})
	w.SetClock("2027-03-20 10:00")
	job(w)
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_update", args{"id": p.ID, "fixed_dates": []string{"04-01", "10-15"}})
	if got := getPlan(w, p.ID).State.DueOn.String(); got != "2027-04-01" {
		t.Errorf("next %s", got)
	}
}
