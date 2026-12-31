package todo_test

import (
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Narrowing a list to a space is reading: who may not write there may do it too.
func TestListOfASpaceForAReader(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Společný", "space": "family"})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Můj"})
	if l := famtest.Do[todo.List](w, "dite", "todo_list", args{"space": "family"}); len(l.Items) != 1 {
		t.Fatalf("child: %+v", l)
	}
}

// Renaming a series in the evening keeps the morning's unfinished occurrence.
func TestSeriesEditKeepsTodaysPassedOccurrence(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2026-12-30 06:00")
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Léky", "due": "2026-12-30T07:00", "repeat": args{"freq": "daily", "count": 3}})
	w.SetClock("2026-12-30 19:00")
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "title": "Prášky"})
	list := open(w)
	if len(list) != 3 || list[0].DueDate.String() != "2026-12-30" || list[0].Title != "Prášky" {
		t.Fatalf("after the edit: %+v", list)
	}
}

// A new day given together with a new repetition is not forgotten.
func TestSeriesNewRepeatStartsOnTheGivenDay(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2027-01-04", "repeat": args{"freq": "weekly"}})
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all",
		"due": "2027-01-07", "repeat": args{"freq": "weekly", "interval": 2}})
	if got.DueDate.String() != "2027-01-07" {
		t.Fatalf("first: %s", got.DueDate)
	}
}

// Moving an interval task "and the following ones" moves the waiting one.
func TestSeriesIntervalMoves(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "due": "2027-01-04", "repeat": args{"freq": "after_done", "after_days": 90}})
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "future", "due": "2027-02-01"})
	if got.DueDate.String() != "2027-02-01" || len(open(w)) != 1 {
		t.Fatalf("moved: %s", got.DueDate)
	}
}
