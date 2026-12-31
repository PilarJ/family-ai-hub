package calendar_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Z68: what was prepared for an occurrence that is no longer there is not left
// open, however it went away, and nobody is told of it.
func TestPreparationOfARemovedOccurrence(t *testing.T) {
	future := args{"scope": "future", "occurrence": "2027-01-02T09:00"}
	with := func(a args, more args) args {
		out := args{}
		for k, v := range a {
			out[k] = v
		}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	for name, c := range map[string]struct {
		op   string
		in   args
		left []string // days something is still to be prepared for
	}{
		"cancel from the second on": {"event_cancel", future, []string{"2027-01-01"}},
		"cancel from the first on":  {"event_cancel", args{"scope": "future", "occurrence": "2027-01-01T09:00"}, nil},
		"cancel all":                {"event_cancel", args{"scope": "all"}, nil},
		"cancel one":                {"event_cancel", args{"scope": "this", "occurrence": "2027-01-02T09:00"}, []string{"2027-01-01"}},
		"the rule ends sooner":      {"event_update", args{"scope": "all", "repeat": args{"freq": "daily", "count": 1}}, []string{"2027-01-01"}},
		"the rule skips a day": {"event_update", args{"scope": "all", "repeat": args{"freq": "daily", "interval": 2, "count": 2}},
			[]string{"2027-01-01", "2027-01-03"}},
		"moved from the second on": {"event_update", with(future, args{"start": "2027-01-07T09:00"}), []string{"2027-01-01", "2027-01-07"}},
		"moved one":                {"event_update", args{"scope": "this", "occurrence": "2027-01-02T09:00", "start": "2027-01-05T09:00"}, []string{"2027-01-01", "2027-01-05"}},
	} {
		for _, when := range []string{"2027-01-01 19:00", "2027-01-02 12:00"} {
			t.Run(name+", tasks back "+when, func(t *testing.T) {
				w := famtest.New(t, catalog)
				ev := create(w, "adam", args{"title": "Trénink", "start": "2027-01-01T09:00", "prepare": true,
					"repeat": args{"freq": "daily", "count": 2}})
				w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, false))
				w.Advance(12345 * time.Millisecond)
				famtest.Do[any](w, "adam", c.op, with(c.in, args{"id": ev.ID, "version": ev.Version}))
				w.SetClock(when)
				w.Advance(12345 * time.Millisecond)
				w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, true))
				tick(w)
				tick(w)
				var days []string
				for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all"}).Items {
					if x.Status == todo.Open {
						days = append(days, x.DueDate.AddDays(1).String())
					}
				}
				slices.Sort(days)
				// What is past and still there stays as it was.
				var want []string
				for _, d := range c.left {
					want = append(want, d)
				}
				if !slices.Equal(days, want) {
					t.Errorf("to prepare for %v, want %v", days, want)
				}
				var told []string
				rows, err := w.Pool.Query(context.Background(), `SELECT DISTINCT p.day::text FROM notices n JOIN event_prep p ON p.todo_id=n.object_id
					JOIN deliveries d ON d.notice_id=n.id WHERE d.state='sent'`)
				w.Must(err)
				for rows.Next() {
					var s string
					w.Must(rows.Scan(&s))
					told = append(told, s)
				}
				for _, d := range told {
					if !slices.Contains(c.left, d) {
						t.Errorf("told of the preparation for %s", d)
					}
				}
			})
		}
	}
}

// Z73: an occurrence collides with every other occurrence, also of its own
// series; only with itself it does not.
func TestMovedOccurrenceCollidesWithItsSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Kroužek", "start": "2027-01-07T17:00", "people": []string{"bara"}, "space": "family",
		"repeat": args{"freq": "weekly", "count": 4}})
	if len(ev.Conflicts) != 0 {
		t.Fatalf("a series with itself: %+v", ev.Conflicts)
	}
	version := func() int { return famtest.Do[calendar.Event](w, "adam", "event_get", args{"id": ev.ID}).Version }
	moved := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "scope": "this",
		"occurrence": "2027-01-07T17:00", "start": "2027-01-14T17:30"})
	if len(moved.Conflicts) != 1 || moved.Conflicts[0].Occurrence != "2027-01-14T17:00" {
		t.Errorf("one moved onto the next: %+v", moved.Conflicts)
	}
	all := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": version(), "scope": "all", "title": "Flétna"})
	if len(all.Conflicts) != 1 || all.Conflicts[0].ID != moved.ID {
		t.Errorf("the series with the one moved: %+v", all.Conflicts)
	}
	rest := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": version(), "scope": "future",
		"occurrence": "2027-01-21T17:00", "start": "2027-01-14T18:00"})
	if len(rest.Conflicts) == 0 {
		t.Errorf("the rest moved onto the first part: %+v", rest.Conflicts)
	}
}
