package todo_test

import (
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// A daily duty is prepared two months ahead. The list of open tasks shows what
// waits and the next one, not sixty rows that push everything else out.
func TestOpenListShowsTheNextOfASeries(t *testing.T) {
	w := famtest.New(t, catalog)
	daily := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Vyčistit filtr", "due": "2027-01-04", "space": "family",
		"assignees": []string{"adam", "bara"}, "rotate": true, "repeat": args{"freq": "daily"}})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Odevzdat přiznání", "due": "2027-02-20", "space": "family"})
	w.SetClock("2027-01-06 08:00") // the 4th and 5th are late, the 6th is today

	days := func(who string, in args) (out []string) {
		for _, item := range famtest.Do[todo.List](w, who, "todo_list", in).Items {
			out = append(out, item.DueDate.String())
		}
		return out
	}
	same := func(name string, got []string, want ...string) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: %v, want %v", name, got, want)
			}
		}
	}
	same("open", days("adam", nil), "2027-01-04", "2027-01-05", "2027-01-06", "2027-01-07", "2027-02-20")
	// The turns alternate: the next one of each person is a different day.
	same("adam", days("adam", args{"assignee": "me"}), "2027-01-04", "2027-01-06", "2027-01-08")
	same("bara", days("bara", args{"assignee": "me"}), "2027-01-05", "2027-01-07")
	if n := len(days("adam", args{"series": daily.SeriesID, "limit": 200})); n < 50 {
		t.Fatalf("the series itself lists %d occurrences", n)
	}
	if n := len(days("adam", args{"view": "week"})); n != 7 {
		t.Fatalf("a week lists %d occurrences", n)
	}
}

// F5: an occurrence without a term is still an open task.
func TestOccurrenceWithoutTermStaysListed(t *testing.T) {
	w := famtest.New(t, catalog)
	first := famtest.Do[todo.Todo](w, "adam", "todo_create", args{"title": "Vyměnit filtr", "due": "2026-12-30",
		"repeat": args{"freq": "after_done", "after_days": 30}})
	famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": first.ID, "version": first.Version, "scope": "this", "due": ""})
	items := famtest.Do[todo.List](w, "adam", "todo_list", nil).Items
	if len(items) != 1 || items[0].ID != first.ID || items[0].DueDate != nil {
		t.Errorf("open tasks: %+v", items)
	}
}
