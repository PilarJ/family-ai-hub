package pets_test

import (
	"context"
	"familyhub/internal/domain"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

// The days around a clock change keep the local time they were meant for.
func TestLocalTimeOverClockChange(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	w.SetClock("2027-03-20 08:00")
	famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "date": "2027-04-04", "remind_days": 7})
	if got := count(w, `SELECT count(*) FROM notices WHERE to_char(at AT TIME ZONE 'Europe/Prague','YYYY-MM-DD HH24:MI')='2027-03-28 09:00'`); got == 0 {
		t.Error("reminder not at 09:00 local")
	}
	w.SetClock("2027-03-29 08:00")
	feed(w, "adam", args{"at": "2027-03-28"})
	if count(w, `SELECT count(*) FROM pet_logs WHERE to_char(at AT TIME ZONE 'Europe/Prague','HH24:MI')='12:00'`) != 1 {
		t.Error("record not at local noon")
	}
}

// Yesterday's care written down today completes yesterday's task as of yesterday.
func TestBackdatedPlannedFeeding(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening",
		"repeat": args{"freq": "after_done", "after_days": 3}})
	w.SetClock("2026-12-31 08:00")
	feed(w, "adam", args{"at": "2026-12-30T18:00"})
	if count(w, `SELECT count(*) FROM pet_logs WHERE state='done' AND on_day='2026-12-30' AND todo_id IS NOT NULL`) != 1 ||
		count(w, `SELECT count(*) FROM pet_logs`) != 1 {
		t.Error("record is not yesterday's")
	}
	if count(w, `SELECT count(*) FROM todos WHERE status='done' AND done_on='2026-12-30'`) != 1 ||
		count(w, `SELECT count(*) FROM todos WHERE status='open' AND due_date='2027-01-02'`) != 1 {
		t.Error("the task or the next one counts from the wrong day")
	}
	today := famtest.Do[pets.Status](w, "adam", "pet_status", args{"pet": "Rex", "type": "feeding", "part": "evening"})
	if len(today.Items) != 1 || today.Items[0].State != pets.Unknown {
		t.Errorf("today claims: %+v", today.Items)
	}
}

// Two parents changing one term leave exactly one reminder.
func TestTermSetAtOnce(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	for round := range 6 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, who := range []string{"adam", "bara"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = famtest.Try[pets.Card](w, who, "pet_term_set",
					args{"label": "vzteklina", "date": []string{"2027-02-01", "2027-03-01"}[i], "remind_days": 7})
			}()
		}
		wg.Wait()
		for _, err := range errs {
			w.Must(err)
		}
		open := count(w, `SELECT count(*) FROM todos WHERE status='open'`)
		linked := count(w, `SELECT count(*) FROM todos t JOIN pet_terms p ON p.todo_id=t.object_id WHERE t.status='open'`)
		if open != 1 || linked != 1 {
			t.Fatalf("round %d: %d open, %d linked", round, open, linked)
		}
	}
}

// A plan shows only the repetition of a series that was made with it.
func TestPlanShowsNoForeignSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	plan := famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "walk", "part": "noon", "repeat": args{"freq": "daily"}}).Plan
	first := openTasks(w)[0]
	famtest.Do[todo.Todo](w, "adam", "todo_cancel", args{"id": first.ID, "scope": "all"})
	famtest.Do[todo.Todo](w, "adam", "todo_create", args{"title": "soukromé", "about": plan.ID, "due": "2026-12-31",
		"repeat": args{"freq": "monthly"}})
	for _, who := range []string{"adam", "bara"} {
		card := famtest.Do[pets.Card](w, who, "pet_get", args{"id": pet.ID})
		if len(card.Plans) != 1 || card.Plans[0].Repeats != "" {
			t.Errorf("%s sees: %+v", who, card.Plans)
		}
	}
}

// A series somebody attached to a plan by hand is not its schedule, also from the
// same space and author.
func TestPlanShowsOnlyItsOwnSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	plan := famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "walk", "part": "noon", "repeat": args{"freq": "daily"}}).Plan
	famtest.Do[todo.Todo](w, "adam", "todo_cancel", args{"id": openTasks(w)[0].ID, "scope": "all"})
	famtest.Do[todo.Todo](w, "adam", "todo_create", args{"title": "jiné", "space": "family", "about": plan.ID, "due": "2026-12-31",
		"repeat": args{"freq": "monthly"}})
	card := famtest.Do[pets.Card](w, "bara", "pet_get", args{"id": pet.ID})
	if len(card.Plans) != 1 || card.Plans[0].Repeats != "" {
		t.Errorf("plans: %+v", card.Plans)
	}
}

// The schedule follows an edit of the series and is told only to who may read it.
func TestPlanScheduleNeedsTheRightToTheSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	plan := famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "walk", "part": "noon", "repeat": args{"freq": "daily"}}).Plan
	repeats := func(who string) string {
		t.Helper()
		card := famtest.Do[pets.Card](w, who, "pet_get", args{"id": pet.ID})
		if len(card.Plans) != 1 || card.Plans[0].ID != plan.ID {
			t.Fatalf("%s: %+v", who, card.Plans)
		}
		return card.Plans[0].Repeats
	}
	daily := repeats("bara")
	if daily == "" {
		t.Fatal("no schedule")
	}
	// "This and following" splits the series; the plan keeps to the new one.
	second := openTasks(w)[1]
	famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": second.ID, "version": second.Version, "scope": "future",
		"repeat": args{"freq": "weekly"}})
	if weekly := repeats("bara"); weekly == "" || weekly == daily {
		t.Errorf("after the split: %q", weekly)
	}

	// A panel that shows the pets and not the tasks.
	w.Publish("panel", domain.ModPets)
	if got := repeats("panel"); got != "" {
		t.Errorf("panel without tasks sees %q", got)
	}
	w.Publish("panel", domain.ModTodo)
	if got := repeats("panel"); got == "" {
		t.Error("panel with tasks sees nothing")
	}

	in := args{"pet": "Rex", "label": "vzteklina", "date": "2027-02-01", "request_id": "t-1"}
	famtest.Do[pets.Card](w, "bara", "pet_term_set", in)
	famtest.Do[pets.Card](w, "bara", "pet_term_set", in)
	_, err := w.Pool.Exec(context.Background(), `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID,
		[]string{"pet_get", "pet_term_set"})
	w.Must(err)
	w.Refused("bara", "pet_term_set", in, domain.ErrNotFound)
	// The identity is read for every request; the test keeps one.
	w.IDs["bara"].Principal.AllowedTools = []string{"pet_get", "pet_term_set"}
	if got := repeats("bara"); got != "" {
		t.Errorf("without todo_get: %q", got)
	}
}

// F6: after splits the card tells the rule that is in effect furthest, whatever
// the times the series were written at.
func TestPlanScheduleFollowsTheLatestSplit(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "walk", "part": "noon", "repeat": args{"freq": "daily"}})
	repeats := func() string {
		t.Helper()
		return famtest.Do[pets.Card](w, "adam", "pet_get", args{"id": pet.ID}).Plans[0].Repeats
	}
	daily := repeats()
	// todo_list shows the next occurrence only; the others are read of the series.
	series := openTasks(w)[0].SeriesID
	all := func() []todo.Todo {
		return famtest.Do[todo.List](w, "adam", "todo_list", args{"series": series}).Items
	}
	at := func(n int, freq string) string {
		t.Helper()
		task := all()[n]
		famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": task.ID, "version": task.Version, "scope": "future",
			"repeat": args{"freq": freq}})
		_, err := w.Pool.Exec(context.Background(), `UPDATE objects SET created_at=now()+interval '1 day'
			WHERE id IN (SELECT object_id FROM object_events WHERE action='split')`)
		w.Must(err)
		return repeats()
	}
	weekly := at(3, "weekly")
	if weekly == "" || strings.HasPrefix(weekly, daily) {
		t.Fatalf("after the split: %q", weekly)
	}
	// Splitting the old part again does not take the place of the later rule.
	if got := at(1, "monthly"); got != weekly {
		t.Errorf("after splitting the old part: %q, want %q", got, weekly)
	}
}
