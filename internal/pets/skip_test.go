package pets_test

import (
	"errors"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

// planned is Rex with tonight's feeding in the plan.
func planned(t *testing.T) (*famtest.World, func() todo.Todo) {
	w := famtest.New(t, catalog)
	rex(w)
	w.SetClock("2026-12-30 08:00")
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
		"repeat": args{"freq": "daily"}, "assignees": []string{"adam"}})
	var id string
	for _, x := range openTasks(w) {
		if x.DueDate != nil && x.DueDate.String() == "2026-12-30" {
			id = x.ID
		}
	}
	w.SetClock("2026-12-30 16:00")
	return w, func() todo.Todo { return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id}) }
}

func says(w *famtest.World) string {
	return famtest.Do[pets.Status](w, "adam", "pet_status", args{"pet": "Rex", "type": "feeding", "part": "evening"}).Text()
}

// Leaving a meal out and taking that back are one fact with the task, also for a
// child who may not change the task.
func TestRemovedSkipOpensTheTaskAgain(t *testing.T) {
	for _, who := range []string{"adam", "dite"} {
		t.Run(who, func(t *testing.T) {
			w, task := planned(t)
			got := feed(w, who, args{"state": "skipped"})
			if task().Status != todo.Skipped || got.Record.TodoID != task().ID || !strings.Contains(says(w), "vynecháno") {
				t.Fatalf("%s %+v %s", task().Status, got.Record, says(w))
			}
			famtest.Do[pets.Removed](w, who, "pet_log_remove", args{"id": got.ID})
			if task().Status != todo.Open || !strings.Contains(says(w), "nevím") {
				t.Fatalf("%s %s", task().Status, says(w))
			}
			// The reminder of the meal comes after all.
			w.SetClock("2026-12-30 18:00")
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
			inbox := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil)
			if len(inbox.Items) != 1 || !strings.Contains(inbox.Items[0].Title, "Rex") {
				t.Fatalf("%+v", inbox.Items)
			}
			// Corrected to given: one record, one done task.
			feed(w, who, nil)
			if task().Status != todo.Done || !strings.Contains(says(w), "ano") || len(dinner(w, "adam").Records) != 1 {
				t.Fatalf("%s %s", task().Status, says(w))
			}
		})
	}
}

// Opening the task again, or finishing it after all, leaves no "left out" behind.
func TestReopenedSkipIsNotConfirmedAnyMore(t *testing.T) {
	w, task := planned(t)
	feed(w, "adam", args{"state": "skipped"})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task().ID})
	if !strings.Contains(says(w), "nevím") {
		t.Fatal(says(w))
	}
	// Skipped in the task list, logged afterwards, then finished and reopened.
	feed(w, "adam", args{"state": "skipped"})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task().ID})
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task().ID})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task().ID})
	if task().Status != todo.Open || !strings.Contains(says(w), "nevím") {
		t.Fatal(task().Status, says(w))
	}
}

// A report of "left out" about a meal already recorded changes neither.
func TestSkipAboutARecordedMealKeepsTheTask(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	feed(w, "adam", nil)
	w.SetClock("2026-12-30 19:00")
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "20:00",
		"repeat": args{"freq": "daily"}, "assignees": []string{"adam"}})
	before := len(openTasks(w))
	if got := feed(w, "adam", args{"state": "skipped"}); !got.Existing {
		t.Fatalf("%+v", got)
	}
	if len(openTasks(w)) != before || !strings.Contains(says(w), "ano") {
		t.Fatal(len(openTasks(w)), says(w))
	}
}

// An extra portion belongs to no task; taking it back leaves the meal as it was.
func TestRemovedExtraPortionLeavesTheTask(t *testing.T) {
	w, task := planned(t)
	feed(w, "adam", args{"state": "skipped"})
	extra := feed(w, "adam", args{"extra": true})
	famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": extra.ID})
	if task().Status != todo.Skipped || !strings.Contains(says(w), "vynecháno") {
		t.Fatal(task().Status, says(w))
	}
}

// What is written down as given cannot be left out in the task. A record of
// somebody's own word stays when the task it finished is opened again.
func TestCareAlreadyGivenIsNotSkipped(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	w.SetClock("2026-12-30 16:00")
	got := feed(w, "adam", nil)
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
		"repeat": args{"freq": "daily"}, "assignees": []string{"adam"}})
	var id string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT object_id::text FROM todos WHERE status='done'`).Scan(&id))
	task := func() todo.Todo { return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id}) }
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": id})
	if _, err := famtest.Try[any](w, "adam", "todo_skip", args{"id": id}); !errors.Is(err, domain.ErrStateConflict) {
		t.Fatal(err)
	}
	if task().Status != todo.Open || !strings.Contains(says(w), "ano") {
		t.Fatalf("%s %s", task().Status, says(w))
	}
	famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": got.ID})
	famtest.Do[any](w, "adam", "todo_skip", args{"id": id})
	if task().Status != todo.Skipped || !strings.Contains(says(w), "vynecháno") {
		t.Fatalf("%s %s", task().Status, says(w))
	}
}

// twice gives a day two tasks of one plan: tomorrow's is moved to today.
func twice(w *famtest.World) string {
	w.T.Helper()
	for _, x := range openTasks(w) {
		if x.DueDate != nil && x.DueDate.String() == "2026-12-31" {
			famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": x.ID, "version": x.Version, "due": "2026-12-30T19:00"})
			return x.ID
		}
	}
	w.T.Fatal("no task for tomorrow")
	return ""
}

// A record taken back is written again from another task that confirms the
// same care, under the name of who finished that one, also a child who may not
// change the task.
func TestCareWrittenAgainNamesWhoFinishedTheTask(t *testing.T) {
	w, _ := planned(t)
	got := feed(w, "adam", nil)
	second := twice(w)
	feed(w, "dite", nil)
	famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": got.ID})
	if s := says(w); !strings.Contains(s, "Dítě") {
		t.Fatal(s)
	}
	var by string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT closed_by::text FROM todos WHERE object_id=$1`, second).Scan(&by))
	if by != w.IDs["dite"].Principal.ID {
		t.Fatal("the task says somebody else finished it")
	}
}

// Taking back a record written by hand leaves no done task without a record.
func TestRemovedManualRecordKeepsTheOtherDoneTaskConfirmed(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	w.SetClock("2026-12-30 16:00")
	got := feed(w, "adam", nil)
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
		"repeat": args{"freq": "daily"}, "assignees": []string{"adam"}})
	famtest.Do[any](w, "bara", "todo_complete", args{"id": twice(w)})
	famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": got.ID})
	if s := says(w); !strings.Contains(s, "Bára") {
		t.Fatal(s)
	}
}
