package calendar_test

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// Z54: a preparation for what was cancelled while the module of tasks was off
// is neither left open nor told of, also when the day has come.
func TestPreparationOfACancelledEventWhileTasksWereOff(t *testing.T) {
	for name, scope := range map[string]string{"the event": "", "one occurrence": "this"} {
		for _, when := range []string{"2026-12-31 09:00", "2027-01-01 19:00", "2027-01-02 12:00"} {
			t.Run(name+" back "+when, func(t *testing.T) {
				w := famtest.New(t, catalog)
				in := args{"title": "Výlet", "start": "2027-01-02T09:00", "prepare": true}
				if scope != "" {
					in["repeat"] = args{"freq": "weekly", "count": 3}
				}
				ev := create(w, "adam", in)
				w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, false))
				cancel := args{"id": ev.ID}
				if scope != "" {
					cancel["scope"], cancel["occurrence"] = scope, "2027-01-02T09:00"
				}
				famtest.Do[any](w, "adam", "event_cancel", cancel)
				w.SetClock(when)
				w.Advance(12345 * time.Millisecond)
				w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, true))
				// The reminders may well be sent before the calendar gets its turn.
				w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
				for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all"}).Items {
					if x.Status == todo.Open && x.Due != "" && x.DueDate != nil && x.DueDate.String() == "2027-01-01" {
						t.Errorf("still to do: %s %s", x.Title, x.Due)
					}
				}
				var told int
				w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM notices n JOIN event_prep p ON p.todo_id=n.object_id
					JOIN deliveries d ON d.notice_id=n.id WHERE p.day='2027-01-02' AND d.state='sent'`).Scan(&told))
				var all int
				w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM deliveries d JOIN notices n ON n.id=d.notice_id
					WHERE n.kind='todo' AND d.state='sent' AND n.at<'2027-01-02'`).Scan(&all))
				if told != 0 || all != 0 {
					t.Errorf("told of the preparation %d, %d", told, all)
				}
			})
		}
	}
}

// The same class: moved while the module of tasks was off, past the old day,
// the preparation goes with the event instead of being made a second time.
func TestPreparationOfAnEventMovedWhileTasksWereOff(t *testing.T) {
	for name, to := range map[string]string{"near": "2027-01-10T09:00", "far": "2027-06-10T09:00"} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			ev := create(w, "adam", args{"title": "Výlet", "start": "2027-01-02T09:00", "prepare": true})
			w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, false))
			famtest.Do[any](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "start": to})
			w.SetClock("2027-01-02 12:00")
			w.Advance(12345 * time.Millisecond)
			w.Must(w.Runner.SetModule(context.Background(), w.IDs["adam"], domain.ModTodo, true))
			tick(w)
			var open []string
			for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all"}).Items {
				if x.Status == todo.Open {
					open = append(open, x.DueDate.String())
				}
			}
			day, _ := time.Parse("2006-01-02", to[:10])
			if want := day.AddDate(0, 0, -1).Format("2006-01-02"); len(open) != 1 || open[0] != want {
				t.Errorf("to do on %v, want %s", open, want)
			}
		})
	}
}

// Time blocked for a task does not start repeating, as at creation.
func TestBlockedTimeDoesNotRepeat(t *testing.T) {
	w := famtest.New(t, catalog)
	task := famtest.Do[todo.Todo](w, "adam", "todo_create", args{"title": "Smlouva"})
	ev := create(w, "adam", args{"title": "Smlouva", "start": "2027-01-07T09:00", "todo_id": task.ID})
	_, err := famtest.Try[any](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "repeat": args{"freq": "weekly"}})
	if domain.AsError(err).Code != domain.ErrInvalid.Code {
		t.Fatalf("%v", err)
	}
}
