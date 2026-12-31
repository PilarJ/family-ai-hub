package calendar_test

// Findings of the second whole-project review.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// preparations are the open tasks to prepare, as a person sees them.
func preparations(w *famtest.World) []string {
	list := famtest.Do[todo.List](w, "adam", "todo_list", famtest.Args{"view": "all"})
	out := []string{}
	for _, t := range list.Items {
		if t.Status != todo.Open {
			continue
		}
		if !strings.Contains(t.Title, "Příprava") && !strings.Contains(t.Title, "Sbalit") {
			continue
		}
		who := []string{}
		for _, p := range t.People {
			who = append(who, p.Name)
		}
		out = append(out, t.Title+" "+strings.Join(who, "+")+" "+t.DueDate.String())
	}
	slices.Sort(out)
	return out
}

// Z27: a preparation task follows the name, the people and the day of its
// event, and keeps what somebody changed on the task.
func TestPreparationFollowsItsEvent(t *testing.T) {
	setup := func(t *testing.T, repeat famtest.Args) (*famtest.World, calendar.Saved) {
		w := famtest.New(t, catalog)
		args := famtest.Args{"title": "Plavání", "start": "2027-01-02T17:00", "space": "family", "people": []string{"adam"}, "prepare": true}
		if repeat != nil {
			args["repeat"] = repeat
		}
		return w, famtest.Do[calendar.Saved](w, "adam", "event_create", args)
	}
	update := func(w *famtest.World, id string, args famtest.Args) calendar.Saved {
		ev := famtest.Do[calendar.Event](w, "adam", "event_get", famtest.Args{"id": id})
		args["id"], args["version"] = id, ev.Version
		return famtest.Do[calendar.Saved](w, "adam", "event_update", args)
	}
	is := func(t *testing.T, w *famtest.World, want ...string) {
		t.Helper()
		if got := preparations(w); !slices.Equal(got, want) {
			t.Errorf("tasks %q, want %q", got, want)
		}
	}
	t.Run("renamed and given away", func(t *testing.T) {
		w, ev := setup(t, nil)
		is(t, w, "Příprava: Plavání adam 2027-01-01")
		update(w, ev.ID, famtest.Args{"title": "Školní výlet", "people": []string{"bara"}})
		is(t, w, "Příprava: Školní výlet bara 2027-01-01")
	})
	t.Run("own title stays", func(t *testing.T) {
		w, ev := setup(t, nil)
		list := famtest.Do[todo.List](w, "adam", "todo_list", famtest.Args{"view": "all"})
		famtest.Do[todo.Todo](w, "adam", "todo_update", famtest.Args{"id": list.Items[0].ID, "version": list.Items[0].Version, "title": "Sbalit plavky"})
		update(w, ev.ID, famtest.Args{"title": "Závody", "people": []string{"bara"}, "start": "2027-01-04T17:00"})
		is(t, w, "Sbalit plavky bara 2027-01-03")
	})
	t.Run("moved far ahead", func(t *testing.T) {
		w, ev := setup(t, nil)
		update(w, ev.ID, famtest.Args{"start": "2027-02-10T17:00"})
		is(t, w, "Příprava: Plavání adam 2027-02-09")
	})
	for _, scope := range []string{"this", "future", "all"} {
		t.Run("series, scope "+scope, func(t *testing.T) {
			w, ev := setup(t, famtest.Args{"freq": "weekly", "count": 3})
			list := famtest.Do[todo.List](w, "adam", "todo_list", famtest.Args{"view": "all"})
			famtest.Do[todo.Todo](w, "adam", "todo_update", famtest.Args{"id": list.Items[0].ID, "version": list.Items[0].Version, "assignees": []string{"bara"}})
			args := famtest.Args{"title": "Výlet", "scope": scope, "start": "2027-01-02T16:00"}
			if scope != "all" {
				args["occurrence"] = "2027-01-02T17:00"
			}
			update(w, ev.ID, args)
			is(t, w, "Příprava: Výlet bara 2027-01-01")
		})
	}
}

// inbox is what the reminding of an event came to: "waiting", "told" or
// "missed" for each of adam's.
func inbox(w *famtest.World, id string) []string {
	w.T.Helper()
	var out []string
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(state ORDER BY at),'{}') FROM notices
		WHERE object_id=$1 AND kind='event' AND principal_id=$2 AND state<>'cancelled'`, id, w.IDs["adam"].Principal.ID).Scan(&out))
	return out
}

// Z34: a reminder that came due while the Hub was off, before it was ever
// planned, is told late or shown as missed; one that had passed when the event
// was entered or moved is not.
func TestReminderThatWasNeverPlannedIsCaughtUp(t *testing.T) {
	tick := func(w *famtest.World) {
		w.T.Helper()
		for range 2 {
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
		}
	}
	// 70 days ahead is past the horizon of planning; the reminder is 60 days
	// before, so it is due 10 days from now.
	create := func(w *famtest.World) string {
		return famtest.Do[calendar.Saved](w, "adam", "event_create", famtest.Args{"title": "Prohlídka", "start": "2027-03-11T19:00",
			"remind_before": []int{60 * 24 * 60}}).ID
	}
	for _, c := range []struct {
		name  string
		late  time.Duration
		state string
	}{{"a little late", 15 * time.Minute, "sent"}, {"days late", 3 * 24 * time.Hour, "missed"}} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			id := create(w)
			tick(w)
			if got := inbox(w, id); len(got) != 0 {
				t.Fatalf("planned already: %v", got)
			}
			w.SetClock("2027-01-10 19:00")
			w.Advance(c.late)
			tick(w)
			if got := inbox(w, id); !slices.Equal(got, []string{c.state}) {
				t.Errorf("%v, want %s", got, c.state)
			}
		})
	}
	t.Run("entered after the moment", func(t *testing.T) {
		w := famtest.New(t, catalog)
		w.SetClock("2027-01-20 12:00")
		id := create(w)
		tick(w)
		w.Advance(2 * time.Hour)
		tick(w)
		if got := inbox(w, id); len(got) != 0 {
			t.Errorf("%v", got)
		}
	})
	t.Run("moved into the past", func(t *testing.T) {
		w := famtest.New(t, catalog)
		id := famtest.Do[calendar.Saved](w, "adam", "event_create", famtest.Args{"title": "Zubař", "start": "2027-01-20T19:00",
			"remind_before": []int{24 * 60}}).ID
		ev := famtest.Do[calendar.Event](w, "adam", "event_get", famtest.Args{"id": id})
		famtest.Do[calendar.Saved](w, "adam", "event_update", famtest.Args{"id": id, "version": ev.Version, "start": "2026-12-30T20:00"})
		tick(w)
		w.Advance(2 * time.Hour)
		tick(w)
		if got := inbox(w, id); len(got) != 0 {
			t.Errorf("%v", got)
		}
	})
}
