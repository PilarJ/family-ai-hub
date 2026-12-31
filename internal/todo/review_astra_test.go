package todo_test

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// sent counts the reminders a person got.
func sent(w *famtest.World) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE state='sent'`).Scan(&n))
	return n
}

// Z5: one recipient, occurrence and moment is one reminder.
func TestRelativeAndExactReminderOfOneMoment(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Lék", "due": "22:00", "remind_at": []string{"2026-12-30T22:00"}})
	w.SetClock("2026-12-30 22:00")
	tick(w)
	if n := sent(w); n != 1 {
		t.Fatalf("%d reminders of %s", n, s.ID)
	}
}

func TestQuietHoursDoNotDoubleAReminder(t *testing.T) {
	for name, before := range map[string][]int{"onto the term": {60, 0}, "two leads onto one end": {120, 90, 0}} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			due := "2026-12-31T07:00"
			if len(before) > 2 {
				due = "2026-12-31T08:00" // both leads wait for 07:00
			}
			famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Lék", "due": due, "remind_before": before})
			want := 1
			for _, at := range []string{"2026-12-31 05:30", "2026-12-31 06:00", "2026-12-31 06:30", "2026-12-31 07:00"} {
				w.SetClock(at)
				tick(w)
			}
			if n := sent(w); n != want {
				t.Fatalf("at seven: %d", n)
			}
		})
	}
}

// Z19: after a short outage the lead and the term are still one moment.
func TestOutageDoesNotDoubleAReminder(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Lék", "due": "2026-12-31T07:00", "remind_before": []int{15, 0}})
	w.SetClock("2026-12-31 07:01")
	tick(w)
	if got := p.take(); len(got) != 1 || sent(w) != 1 {
		t.Fatalf("phone: %d, inbox: %d", len(got), sent(w))
	}
}

// Several workers deciding at once still leave exactly one reminder of each task.
func TestWorkersAgreeOnOneReminder(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	const tasks = 12
	for i := range tasks {
		famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": fmt.Sprintf("Lék %d", i), "due": "2026-12-31T07:00", "remind_before": []int{15, 0}})
	}
	w.SetClock("2026-12-31 07:01")
	var g sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		g.Go(func() { errs[i] = (&notify.Worker{Runner: w.Runner}).Tick(ctx) })
	}
	g.Wait()
	w.Must(errors.Join(errs...))
	tick(w)
	// The phone text is general on purpose, so the tasks are told apart in the inbox.
	var each int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(DISTINCT object_id) FROM notices WHERE state='sent'`).Scan(&each))
	if n := len(p.take()); n != tasks || sent(w) != tasks || each != tasks {
		t.Fatalf("phone: %d, inbox: %d of %d tasks", n, sent(w), each)
	}
}

// Without the exact reminder the lead stays.
func TestLeadStaysWhenTheTermIsTakenAway(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Lék", "due": "2026-12-31T07:00", "remind_before": []int{15, 0}})
	w.SetClock("2026-12-31 06:50")
	tick(w)
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "remind_before": []int{15}})
	w.SetClock("2026-12-31 07:00")
	tick(w)
	if n := sent(w); n != 1 {
		t.Fatalf("%d", n)
	}
}

// openOne is the one waiting occurrence of an interval.
func openOne(w *famtest.World) todo.Todo {
	w.T.Helper()
	list := famtest.Do[todo.List](w, "adam", "todo_list", nil).Items
	if len(list) != 1 {
		w.T.Fatalf("open: %+v", list)
	}
	return list[0]
}

// Z28: done early, the next one keeps its interval.
func TestEarlyCompletionKeepsTheInterval(t *testing.T) {
	for _, closing := range []string{"todo_complete", "todo_skip", "todo_cancel"} {
		t.Run(closing, func(t *testing.T) {
			w := famtest.New(t, catalog)
			first := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "due": "2026-12-31",
				"repeat": args{"freq": "after_done", "after_days": 1}})
			famtest.Do[any](w, "adam", closing, args{"id": first.ID})
			next := openOne(w)
			if next.DueDate.String() != "2026-12-31" {
				t.Fatalf("next: %s", next.DueDate)
			}
			// Back and again: still one, on the same day.
			famtest.Do[any](w, "adam", "todo_reopen", args{"id": first.ID})
			if got := openOne(w); closing != "todo_cancel" && got.ID != first.ID {
				t.Fatalf("reopened: %+v", got)
			}
			famtest.Do[any](w, "adam", closing, args{"id": first.ID})
			next = openOne(w)
			famtest.Do[any](w, "adam", closing, args{"id": next.ID})
			if got := openOne(w); got.DueDate.String() != "2026-12-31" {
				t.Fatalf("third: %s", got.DueDate)
			}
			// An edit of the whole series leaves the one that waits alone on its day.
			cur := openOne(w)
			famtest.Do[any](w, "adam", "todo_update", args{"id": cur.ID, "version": cur.Version, "scope": "all", "title": "Zalít květiny"})
			if got := openOne(w); got.ID != cur.ID || got.DueDate.String() != "2026-12-31" || got.Title != "Zalít květiny" {
				t.Fatalf("edited: %+v", got)
			}
		})
	}
}

// Z32: the day of a task is the day where the task lives.
func TestOneDayForEveryWayOfClosing(t *testing.T) {
	for _, closing := range []string{"todo_complete", "todo_skip", "todo_cancel"} {
		t.Run(closing, func(t *testing.T) {
			w := famtest.New(t, catalog)
			w.SetClock("2027-01-01 01:00") // still New Year's Eve in New York
			s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "time_zone": "America/New_York",
				"repeat": args{"freq": "after_done", "after_days": 1}})
			famtest.Do[any](w, "adam", closing, args{"id": s.ID})
			if got := openOne(w); s.DueDate.String() != "2026-12-31" || got.DueDate.String() != "2027-01-01" {
				t.Fatalf("first %s, next %s", s.DueDate, got.DueDate)
			}
		})
	}
}

// Z42: a whole series does not move blocked time, and says so.
func TestSeriesEditRefusesToMoveTheEvent(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Trénink", "due": "2026-12-31T17:00", "repeat": args{"freq": "daily"}})
	w.Refused("adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "due": "18:00", "move_event": true}, domain.ErrInvalid)
}

// Z43: an interval that came to one day twice turns into fixed days.
func TestIntervalOfOneDayTwiceTurnsFixed(t *testing.T) {
	for _, scope := range []string{"all", "future"} {
		t.Run(scope, func(t *testing.T) {
			w := famtest.New(t, catalog)
			first := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zalít", "due": "2026-12-31",
				"repeat": args{"freq": "after_done", "after_days": 1}})
			famtest.Do[any](w, "adam", "todo_complete", args{"id": first.ID})
			next := openOne(w)
			famtest.Do[any](w, "adam", "todo_update", args{"id": next.ID, "version": next.Version, "scope": scope, "repeat": args{"freq": "daily"}})
			var open, done int
			w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status='open' AND object_id=$1), count(*) FILTER (WHERE status='done') FROM todos`,
				next.ID).Scan(&open, &done))
			if open != 1 || done != 1 {
				t.Fatalf("open %d, done %d", open, done)
			}
		})
	}
}
