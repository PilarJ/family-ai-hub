package kids_test

import (
	"reflect"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/kids"
	"familyhub/internal/todo"
)

func status(w *famtest.World, id string) string {
	w.T.Helper()
	return famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": id}).Status
}

// A parent gets to it late: the follow-up of an interval is done already. The
// older completion can still be refused; it stays closed, points stay right.
func TestRejectAfterTheNextOneWasDone(t *testing.T) {
	for name, together := range map[string]bool{"own": false, "together": true} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			in := args{"approval": true, "repeat": args{"freq": "after_done", "after_days": 1}}
			if together {
				in["children"], in["together"] = []string{"dite", "eva"}, true
			}
			chore(w, in)
			monday := only(w, "dite").TaskID
			famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": monday})
			w.SetClock("2026-12-31 19:00")
			tuesday := only(w, "dite").TaskID
			famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": tuesday})

			got := famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": monday, "approve": false, "round": 1})
			if got.State != "rejected" || !strings.Contains(got.Text(), "nepřipsaly") {
				t.Fatalf("%+v %s", got, got.Text())
			}
			waiting := board(w, "adam").Waiting
			if status(w, monday) != todo.Done || balance(w, "dite") != 0 || len(waiting) != 1 || waiting[0].TaskID != tuesday {
				t.Fatalf("%s %d %+v", status(w, monday), balance(w, "dite"), waiting)
			}
			// Again is alike; the other decision is not.
			famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": monday, "approve": false, "round": 1})
			w.Refused("adam", "kids_approve", args{"id": monday, "approve": true, "round": 1}, domain.ErrStateConflict)
			famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": tuesday, "approve": true, "round": 1})
			if balance(w, "dite") != 5 || count(w, `SELECT count(*) FROM kids_completions WHERE state='rejected'`) != 1 {
				t.Fatal(balance(w, "dite"))
			}
		})
	}
}

// Where the older one can be opened again, it is: a fixed series, and an
// interval whose follow-up nobody has started. A chore that ended is not.
func TestRejectOpensAgainWherePossible(t *testing.T) {
	for name, repeat := range map[string]args{"fixed": {"freq": "daily"}, "interval": {"freq": "after_done", "after_days": 1}} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			chore(w, args{"approval": true, "repeat": repeat})
			first := only(w, "dite").TaskID
			famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": first})
			got := famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": first, "approve": false, "round": 1})
			if got.State != kids.Todo || status(w, first) != todo.Open || only(w, "dite").TaskID != first {
				t.Fatalf("%+v %s", got, status(w, first))
			}
		})
	}
	w := world(t)
	made := chore(w, args{"approval": true})[0]
	first := only(w, "dite").TaskID
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": first})
	famtest.Do[kids.Chore](w, "adam", "kids_chore_update", args{"id": made.ID, "version": made.Version, "active": false})
	got := famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": first, "approve": false, "round": 1})
	if got.State != "rejected" || status(w, first) != todo.Done || len(of(w, "dite").Chores) != 0 {
		t.Fatalf("%+v %s", got, status(w, first))
	}
}

// A shared device repeats its request after an outage and gets the same answer,
// also about a chore it cannot read by itself.
func TestSharedDeviceRepeatsItsRequest(t *testing.T) {
	for _, who := range []string{"panel", "hlas"} {
		w := world(t)
		w.Publish(who, domain.ModKids)
		chore(w, args{})
		a := args{"id": only(w, "dite").TaskID, "request_id": "tick-1"}
		first := famtest.Do[kids.Ticked](w, who, "kids_done", a)
		if again := famtest.Do[kids.Ticked](w, who, "kids_done", a); !reflect.DeepEqual(again, first) {
			t.Errorf("%s: %+v, then %+v", who, first, again)
		}
		if n := balance(w, "dite"); n != 5 {
			t.Errorf("%s: %d points", who, n)
		}
	}
}
