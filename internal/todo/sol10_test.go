package todo_test

import (
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// S14: a change of a series is a change of each of its occurrences. Who holds a
// version from before, of a closed one too, cannot overwrite or end the series;
// without anybody between, the version that was returned is enough.
func TestAnOlderVersionDoesNotOverwriteTheSeries(t *testing.T) {
	for _, kind := range []struct {
		name   string
		repeat args
	}{
		{"fixed", args{"freq": "daily", "count": 6}},
		{"interval", args{"freq": "after_done", "after_days": 2}},
	} {
		start := func(t *testing.T) (*famtest.World, todo.Todo, todo.Todo) {
			w := famtest.New(t, catalog)
			s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "2027-01-02", "repeat": kind.repeat})
			famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
			done := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID})
			return w, done, open(w)[0]
		}
		changes := map[string]args{
			"renamed":  {"scope": "all", "title": "Popelnice"},
			"new rule": {"scope": "all", "repeat": args{"freq": "weekly", "count": 3}},
			"split":    {"scope": "future", "note": "ven"},
		}
		ends := map[string]args{"ended": {"scope": "all"}, "ended from here": {"scope": "future"}}
		for name, change := range merge(changes, ends) {
			op := "todo_update"
			if _, ok := ends[name]; ok {
				op = "todo_cancel"
			}
			t.Run(kind.name+", "+name+" by somebody else", func(t *testing.T) {
				w, done, next := start(t)
				in := args{"id": next.ID, "version": next.Version}
				for k, v := range change {
					in[k] = v
				}
				famtest.Do[todo.Saved](w, "bara", op, in)
				for _, held := range []todo.Todo{done, next} {
					for _, scope := range []string{"all", "future"} {
						w.Refused("adam", "todo_update", args{"id": held.ID, "version": held.Version, "scope": scope, "title": "Staré"}, domain.ErrVersionConflict)
						w.Refused("adam", "todo_cancel", args{"id": held.ID, "version": held.Version, "scope": scope}, domain.ErrVersionConflict)
					}
				}
			})
		}
		for _, from := range []string{"a done one", "an open one"} {
			t.Run(kind.name+", one after another from "+from, func(t *testing.T) {
				w, x, next := start(t)
				if from == "an open one" {
					x = next
				}
				for _, change := range []args{{"scope": "all", "title": "A"}, {"scope": "all", "priority": "high"}} {
					change["id"], change["version"] = x.ID, x.Version
					got := famtest.Do[todo.Saved](w, "adam", "todo_update", change)
					if now := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": got.ID}); now.Version != got.Version {
						t.Fatalf("returned version %d, it is %d", got.Version, now.Version)
					}
					x = got.Todo
				}
				got := famtest.Do[todo.Saved](w, "adam", "todo_cancel", args{"id": x.ID, "version": x.Version, "scope": "all"})
				if now := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": got.ID}); now.Version != got.Version {
					t.Errorf("after ending: returned %d, it is %d", got.Version, now.Version)
				}
			})
		}
	}
}

func merge(a, b map[string]args) map[string]args {
	out := map[string]args{}
	for _, m := range []map[string]args{a, b} {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}
