package todo_test

import (
	"cmp"
	"slices"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// open are all open tasks by their term, prepared occurrences included.
func open(w *famtest.World) []todo.Todo {
	w.T.Helper()
	list := famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all", "limit": 200}).Items
	list = slices.DeleteFunc(list, func(t todo.Todo) bool { return t.Status != todo.Open })
	slices.SortStableFunc(list, func(a, b todo.Todo) int { return cmp.Compare(term(a), term(b)) })
	return list
}

func term(t todo.Todo) string {
	switch {
	case t.DueAt != nil:
		return t.DueAt.UTC().Format(time.RFC3339)
	case t.DueDate != nil:
		return t.DueDate.String()
	}
	return "~"
}

func TestTyresStayFixed(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Přezout", "due": "2027-01-01", "space": "family",
		"repeat": args{"freq": "yearly", "year_dates": []string{"04-01", "11-01"}}})
	if s.DueDate.String() != "2027-04-01" {
		t.Fatalf("first: %s", s.DueDate)
	}
	w.SetClock("2027-04-20 18:00") // done late
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
	list := open(w)
	if len(list) != 1 || list[0].DueDate.String() != "2027-11-01" {
		t.Fatalf("autumn: %+v", list)
	}
	tick(w)
	tick(w)
	if n := len(open(w)); n != 1 {
		t.Fatalf("%d occurrences after the job", n)
	}
}

func TestFilterAfterDone(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "due": "2026-12-31", "space": "family",
		"repeat": args{"freq": "after_done", "after_days": 90}})
	w.SetClock("2027-01-10 12:00")
	var wg sync.WaitGroup
	for _, who := range []string{"adam", "bara"} {
		wg.Go(func() {
			if _, err := famtest.Try[todo.Saved](w, who, "todo_complete", args{"id": s.ID, "done_on": "2027-01-08"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	list := open(w)
	if len(list) != 1 || list[0].DueDate.String() != "2027-04-08" {
		t.Fatalf("next: %+v", list)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_reopen", args{"id": s.ID})
	if list = open(w); len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("reopened: %+v", list)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
	next := open(w)[0]
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": next.ID})
	w.Refused("adam", "todo_reopen", args{"id": s.ID}, domain.ErrStateConflict)
}

func TestRotationAndScopes(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2027-01-04T18:00", "space": "family",
		"assignees": []string{"adam", "bara"}, "rotate": true, "repeat": args{"freq": "weekly", "weekdays": []string{"mo"}, "count": 6}})
	list := open(w)
	if len(list) != 6 || list[0].People[0].Name != "adam" || list[1].People[0].Name != "bara" || list[2].People[0].Name != "adam" {
		t.Fatalf("rotation: %+v", list)
	}
	// One occurrence moves alone.
	second := list[1]
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": second.ID, "version": second.Version, "due": "2027-01-12T19:00"})
	// From the third on it is called otherwise and is later.
	third := list[2]
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": third.ID, "version": third.Version, "scope": "future", "title": "Popelnice", "due": "19:30"})
	if got.Title != "Popelnice" || got.Due != "po 18. 1. 2027 19:30" {
		t.Fatalf("future: %+v", got.Todo)
	}
	list = open(w)
	if len(list) != 6 {
		t.Fatalf("%d occurrences after the split", len(list))
	}
	for i, x := range list {
		want := "Popelnice"
		if i < 2 {
			want = "Koš"
		}
		if x.Title != want {
			t.Errorf("%d is %s", i, x.Title)
		}
	}
	if list[0].ID != s.ID || list[1].DueDate.String() != "2027-01-12" || list[2].People[0].Name != "adam" || list[3].People[0].Name != "bara" {
		t.Errorf("kept: %+v", list[:4])
	}
	// Skipping leaves the rest, ending the series clears it.
	famtest.Do[todo.Saved](w, "adam", "todo_skip", args{"id": list[2].ID})
	if n := len(open(w)); n != 5 {
		t.Errorf("%d after a skip", n)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_cancel", args{"id": list[3].ID, "scope": "future"})
	if n := len(open(w)); n != 2 {
		t.Errorf("%d after the end", n)
	}
	tick(w)
	if n := len(open(w)); n != 2 {
		t.Errorf("%d after the job", n)
	}
}

func TestSpringForward(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2027-03-27 12:00")
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "V noci", "due": "2027-03-28T02:30", "repeat": args{"freq": "daily", "count": 2}})
	list := open(w)
	if len(list) != 2 || list[0].DueAt.Format("15:04") != "01:30" || list[1].DueAt.Format("15:04") != "00:30" {
		t.Fatalf("UTC: %v %v", list[0].DueAt, list[1].DueAt)
	}
}
