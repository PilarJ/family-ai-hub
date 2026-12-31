package todo_test

import (
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// The ways a person stops reading the tasks of a space, and the way back. A
// task never moves to another space, so losing a narrower circle is the third.
var losses = []struct{ name, space, lose, back string }{
	{"leaves the space", "family",
		`UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND revoked_at IS NULL AND space_id=$2`,
		`INSERT INTO memberships(principal_id,space_id,role) VALUES($1,$2,'parent')`},
	{"account disabled", "family",
		`UPDATE principals SET status='disabled' WHERE id=$1 AND $2::uuid IS NOT NULL`,
		`UPDATE principals SET status='active' WHERE id=$1 AND $2::uuid IS NOT NULL`},
	{"loses the parents' space", "rodice",
		`UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND revoked_at IS NULL AND space_id=$2`,
		`INSERT INTO memberships(principal_id,space_id,role) VALUES($1,$2,'parent')`},
}

func access(w *famtest.World, q, who, space string) {
	w.T.Helper()
	_, err := w.Pool.Exec(ctx, q, w.IDs[who].Principal.ID, w.Spaces[space])
	w.Must(err)
}

func later1h(w *famtest.World) {
	w.T.Helper()
	w.Advance(time.Hour + time.Minute)
	tick(w)
}

// A task each does alone ends once all who can still read it have done it,
// though nobody edits it.
func TestATaskDoesNotWaitForSomebodyWithoutAccess(t *testing.T) {
	for _, l := range losses {
		for _, k := range []struct {
			name   string
			repeat args
			open   int // after it has ended
		}{
			{"one task", nil, 0},
			{"fixed series", args{"freq": "daily", "count": 3}, 2},
			{"interval", args{"freq": "after_done", "after_days": 7}, 1},
		} {
			t.Run(l.name+", "+k.name, func(t *testing.T) {
				w := famtest.New(t, catalog)
				tick(w)
				in := args{"title": "Zalít", "space": l.space, "due": "2027-01-02", "assignees": []string{"adam", "bara"}, "everyone": true}
				if k.repeat != nil {
					in["repeat"] = k.repeat
				}
				s := famtest.Do[todo.Saved](w, "adam", "todo_create", in)
				get := func() todo.Todo { return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID}) }
				famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
				later1h(w)
				if get().Status != todo.Open {
					t.Fatal("ended while everybody still reads it")
				}
				access(w, l.lose, "bara", l.space)
				later1h(w)
				if x := get(); x.Status != todo.Done {
					t.Fatalf("still %s: %+v", x.Status, x.People)
				}
				check := func() {
					t.Helper()
					if n := len(open(w)); n != k.open || get().Status != todo.Done {
						t.Errorf("%d open, the first %s", n, get().Status)
					}
				}
				check()
				if k.name == "interval" {
					if p := open(w)[0].People; len(p) != 1 || p[0].Name != "adam" {
						t.Errorf("next is for %+v", p)
					}
				}
				access(w, l.back, "bara", l.space)
				later1h(w)
				check()
			})
		}
	}
}

func TestATaskNobodyDidStaysWithoutAccess(t *testing.T) {
	for _, l := range losses {
		t.Run(l.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			tick(w)
			s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "space": l.space,
				"assignees": []string{"bara"}, "everyone": true})
			access(w, l.lose, "bara", l.space)
			later1h(w)
			if x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID}); x.Status != todo.Open {
				t.Errorf("%s: %+v", x.Status, x.People)
			}
		})
	}
}

// Somebody did it and nobody of its people reads it any more: it ends as well.
func TestATaskAllItsPeopleLeftEndsIfOneDidIt(t *testing.T) {
	w := famtest.New(t, catalog)
	tick(w)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "space": "family",
		"assignees": []string{"bara", "dite"}, "everyone": true})
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID, "person": "bara"})
	for _, who := range []string{"bara", "dite"} {
		access(w, losses[1].lose, who, "family")
	}
	later1h(w)
	if x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": s.ID}); x.Status != todo.Done {
		t.Errorf("still %s: %+v", x.Status, x.People)
	}
}
