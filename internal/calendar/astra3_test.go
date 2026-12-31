package calendar_test

// Findings of the third whole-project review.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// Z39: a task and the time blocked for it say one thing once, also when quiet
// hours bring their different leads together.
func TestQuietHoursDoNotDoubleTaskAndBlockedTime(t *testing.T) {
	for _, c := range []struct {
		name string
		at   []string // when the worker runs
	}{
		{"on time", []string{"06:45", "07:00", "07:05"}},
		{"after an outage", []string{"07:10"}},
		{"off until the end of quiet hours", []string{"07:00"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-03T08:00", "remind_before": []int{75}})
			create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{60}})
			tick := func() { w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx)) }
			tick()
			for _, at := range c.at {
				w.SetClock("2027-01-03 " + at)
				w.Advance(12345 * time.Millisecond)
				tick()
			}
			var told int
			w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE principal_id=$1 AND state='sent'`, w.IDs["adam"].Principal.ID).Scan(&told))
			if told != 1 {
				t.Errorf("told %d times", told)
			}
		})
	}
}

// Z40: with the module of tasks off the preparations wait; nothing is taken
// back and nothing forgotten.
func TestPreparationWaitsForTheModuleOfTasks(t *testing.T) {
	for _, c := range []struct {
		name string
		done bool
	}{{"done early", true}, {"open and changed by hand", false}} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			create(w, "adam", args{"title": "Výlet", "start": "2027-01-02T09:00", "prepare": true})
			list := func() []todo.Todo { return famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all"}).Items }
			made := list()[0]
			if c.done {
				famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": made.ID})
			} else {
				famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": made.ID, "version": made.Version, "title": "Sbalit batoh"})
			}
			want := titles(list())
			job := func() {
				w.Advance(2*time.Hour + 12345*time.Millisecond)
				w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			}
			w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, false))
			job()
			w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, true))
			job()
			job()
			if got := titles(list()); !slices.Equal(got, want) {
				t.Errorf("tasks %q, want %q", got, want)
			}
		})
	}
}

// A preparation done stays done also when the preparing is taken off the event
// and put back.
func TestPreparationDoneIsNotMadeAgain(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Výlet", "start": "2027-01-02T09:00", "prepare": true})
	list := func() []todo.Todo { return famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all"}).Items }
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": list()[0].ID})
	for _, on := range []bool{false, true} {
		now := get(w, "adam", ev.ID)
		famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": now.Version, "prepare": on})
	}
	if got := titles(list()); len(got) != 1 || !strings.HasSuffix(got[0], "done") {
		t.Errorf("%q", got)
	}
}

func titles(list []todo.Todo) []string {
	var out []string
	for _, t := range list {
		out = append(out, t.Title+" "+t.Status)
	}
	slices.Sort(out)
	return out
}
