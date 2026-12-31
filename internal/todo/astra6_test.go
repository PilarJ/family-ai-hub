package todo_test

import (
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Z82: an interval counts from the latest day somebody really did a part,
// whatever the order the parts were written down in and whatever closes the
// task.
func TestTheLatestRealDayClosesATaskOfEveryone(t *testing.T) {
	names := []string{"adam", "bara", "dite"}
	days := map[string]string{"adam": "2027-01-09", "bara": "2027-01-10", "dite": "2027-01-08"}
	start := func(t *testing.T) (*famtest.World, string) {
		w := famtest.New(t, catalog)
		tick(w)
		s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "space": "family", "due": "2027-01-02",
			"assignees": names, "everyone": true, "repeat": args{"freq": "after_done", "after_days": 7}})
		w.SetClock("2027-01-12 09:00")
		return w, s.ID
	}
	done := func(w *famtest.World, id, who, day string) {
		famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": id, "person": who, "done_on": day})
	}
	check := func(t *testing.T, w *famtest.World, id, on, next string) {
		t.Helper()
		x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id})
		if x.Status != todo.Done || x.DoneOn == nil || x.DoneOn.String() != on {
			t.Fatalf("%s, done on %v", x.Status, x.DoneOn)
		}
		if list := open(w); len(list) != 1 || list[0].DueDate.String() != next {
			t.Errorf("next: %+v", list)
		}
	}
	orders := [][]string{{"adam", "bara", "dite"}, {"adam", "dite", "bara"}, {"bara", "adam", "dite"},
		{"bara", "dite", "adam"}, {"dite", "adam", "bara"}, {"dite", "bara", "adam"}}
	for _, order := range orders {
		t.Run(order[0]+" "+order[1]+" "+order[2], func(t *testing.T) {
			w, id := start(t)
			for _, who := range order {
				done(w, id, who, days[who])
			}
			check(t, w, id, "2027-01-10", "2027-01-17")
		})
	}
	// The last one does not do it: taken off, or without access any more.
	for name, closing := range map[string]func(w *famtest.World, id string){
		"taken off": func(w *famtest.World, id string) {
			x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id})
			famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": id, "version": x.Version, "assignees": []string{"adam", "bara"}})
		},
		"taken off the series": func(w *famtest.World, id string) {
			x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id})
			famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": id, "version": x.Version, "scope": "all", "assignees": []string{"adam", "bara"}})
		},
		"without access": func(w *famtest.World, _ string) {
			access(w, losses[0].lose, "dite", "family")
			later1h(w)
		},
	} {
		for _, order := range [][]string{{"adam", "bara"}, {"bara", "adam"}} {
			t.Run(name+", "+order[0]+" first", func(t *testing.T) {
				w, id := start(t)
				for _, who := range order {
					done(w, id, who, days[who])
				}
				closing(w, id)
				check(t, w, id, "2027-01-10", "2027-01-17")
			})
		}
	}
	// Opened again: what is taken back no longer counts, what stays does.
	t.Run("opened again as a whole", func(t *testing.T) {
		w, id := start(t)
		for _, who := range names {
			done(w, id, who, days[who])
		}
		famtest.Do[todo.Saved](w, "adam", "todo_reopen", args{"id": id})
		for _, who := range names {
			done(w, id, who, "2027-01-07")
		}
		check(t, w, id, "2027-01-07", "2027-01-14")
	})
	t.Run("one part opened again", func(t *testing.T) {
		w, id := start(t)
		for _, who := range []string{"dite", "bara", "adam"} {
			done(w, id, who, days[who])
		}
		famtest.Do[todo.Saved](w, "dite", "todo_reopen", args{"id": id})
		famtest.Do[todo.Saved](w, "dite", "todo_complete", args{"id": id, "done_on": "2027-01-11"})
		check(t, w, id, "2027-01-11", "2027-01-18")
		famtest.Do[todo.Saved](w, "dite", "todo_reopen", args{"id": id})
		famtest.Do[todo.Saved](w, "dite", "todo_complete", args{"id": id, "done_on": "2027-01-06"})
		check(t, w, id, "2027-01-10", "2027-01-17")
	})
}
