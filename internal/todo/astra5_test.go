package todo_test

import (
	"slices"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Z66: however the people of a task change, one that everybody left on it has
// done is finished, and an interval goes on.
func TestTheLastPersonTakenOffFinishesTheTask(t *testing.T) {
	interval := args{"freq": "after_done", "after_days": 7}
	for _, c := range []struct {
		name   string
		repeat args
		change args
		waits  int // open tasks afterwards
		people int // on the next one
	}{
		{"one task", nil, args{"assignees": []string{"adam"}}, 0, 0},
		{"interval, this one", interval, args{"assignees": []string{"adam"}}, 1, 2},
		{"interval, the series", interval, args{"scope": "all", "assignees": []string{"adam"}}, 1, 1},
		{"interval, from here on", interval, args{"scope": "future", "assignees": []string{"adam"}}, 1, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			in := args{"title": "Zalít", "space": "family", "due": "2027-01-02", "assignees": []string{"adam", "bara"}, "everyone": true}
			if c.repeat != nil {
				in["repeat"] = c.repeat
			}
			s := famtest.Do[todo.Saved](w, "adam", "todo_create", in)
			part := famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
			c.change["id"], c.change["version"] = s.ID, part.Version
			famtest.Do[todo.Saved](w, "adam", "todo_update", c.change)
			got := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID})
			if got.Status != todo.Done {
				t.Errorf("still %s: %+v", got.Status, got.People)
			}
			if list := open(w); len(list) != c.waits {
				t.Errorf("%d open", len(list))
			} else if c.waits == 1 && len(list[0].People) != c.people {
				t.Errorf("next: %+v", list[0])
			}
		})
	}
}

func assigned(w *famtest.World) string {
	var out []string
	for _, x := range open(w) {
		var who []string
		for _, p := range x.People {
			who = append(who, p.Name)
		}
		out = append(out, strings.Join(who, "+"))
	}
	return strings.Join(out, " ")
}

// Z67: a change of what a series says leaves who does what; a change of who
// takes turns counts the occurrences changed on their own as well.
func TestAnEditOfASeriesKeepsTheTurns(t *testing.T) {
	start := func(t *testing.T) (*famtest.World, []todo.Todo) {
		w := famtest.New(t, catalog)
		famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "2027-01-02T18:00",
			"assignees": []string{"adam", "bara"}, "rotate": true, "repeat": args{"freq": "daily", "count": 4}})
		list := open(w)
		famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": list[1].ID, "version": list[1].Version, "note": "jen papír"})
		return w, open(w)
	}
	const turns = "adam bara adam bara"
	for _, scope := range []string{"all", "future"} {
		for name, change := range map[string]args{
			"title": {"title": "Popelnice"}, "note": {"note": "ven"}, "priority": {"priority": "high"}, "quiet": {"quiet": true},
			"reminder": {"remind_before": []int{30}}, "time": {"due": "19:00"}, "same people": {"assignees": []string{"adam", "bara"}},
		} {
			for _, from := range []int{0, 2} {
				w, list := start(t)
				in := args{"id": list[from].ID, "version": list[from].Version, "scope": scope}
				for k, v := range change {
					in[k] = v
				}
				famtest.Do[todo.Saved](w, "adam", "todo_update", in)
				if got := assigned(w); got != turns {
					t.Errorf("%s of %s from %d: %s", name, scope, from, got)
				}
			}
		}
	}
	// The people change: the one changed on its own keeps its person and its turn.
	w, list := start(t)
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": list[0].ID, "version": list[0].Version, "scope": "all",
		"assignees": []string{"bara", "adam"}})
	if got := assigned(w); got != "bara bara bara adam" {
		t.Errorf("new order: %s", got)
	}
	// The same with the rule: every day still, one more of them.
	w, list = start(t)
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": list[0].ID, "version": list[0].Version, "scope": "all",
		"repeat": args{"freq": "daily", "count": 5}})
	if got := assigned(w); got != turns+" adam" {
		t.Errorf("new rule: %s", got)
	}
}

// Z67 for an interval: renaming the waiting one does not hand it to another.
func TestRenamingAnIntervalKeepsWhoIsNext(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "space": "family", "due": "2027-01-02",
		"assignees": []string{"adam", "bara"}, "rotate": true, "repeat": args{"freq": "after_done", "after_days": 1}})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "assignees": []string{"bara"}})
	got := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": got.Version, "scope": "all", "title": "Zalít kytky"})
	if who := assigned(w); who != "bara" {
		t.Errorf("after the rename: %s", who)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
	if who := assigned(w); !slices.Contains([]string{"bara"}, who) {
		t.Errorf("next: %s", who)
	}
}
