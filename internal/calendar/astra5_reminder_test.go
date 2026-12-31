package calendar_test

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// An occurrence that gets a record of its own is the same occurrence: what was
// said or put off is not said again for it.
func TestReminderStaysWithTheOccurrence(t *testing.T) {
	for name, more := range map[string]args{
		"renamed":             {"scope": "this", "title": "Zkouška"},
		"place":               {"scope": "this", "place": "Hala"},
		"the rest renamed":    {"scope": "future", "title": "Zkouška"},
		"the rest gets place": {"scope": "future", "place": "Hala"},
	} {
		for _, after := range []bool{true, false} { // the change follows the reminder, or comes before it
			t.Run(name, func(t *testing.T) {
				w := famtest.New(t, catalog)
				// The second occurrence, so that "future" splits the series.
				ev := create(w, "adam", args{"title": "Trénink", "start": "2027-01-01T09:00", "remind_before": []int{60},
					"repeat": args{"freq": "daily", "count": 3}})
				change := args{"id": ev.ID, "version": ev.Version, "occurrence": "2027-01-02T09:00"}
				for k, v := range more {
					change[k] = v
				}
				said := func() (n int) {
					w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM deliveries d JOIN notices n ON n.id=d.notice_id
						WHERE d.state='sent' AND n.occurrence='2027-01-02T09:00'`).Scan(&n))
					return n
				}
				w.SetClock("2027-01-02 08:00")
				w.Advance(12345 * time.Millisecond)
				if after {
					tick(w)
					if said() != 1 {
						t.Fatalf("said %d times", said())
					}
					w.Advance(12345 * time.Millisecond)
				}
				famtest.Do[calendar.Saved](w, "adam", "event_update", change)
				tick(w)
				tick(w)
				if said() != 1 {
					t.Errorf("after %v: said %d times", after, said())
				}
			})
		}
	}
}

// What was put off stays put off.
func TestPostponedReminderStaysWithTheOccurrence(t *testing.T) {
	for _, scope := range []string{"this", "future"} {
		t.Run(scope, func(t *testing.T) {
			w := famtest.New(t, catalog)
			ev := create(w, "adam", args{"title": "Trénink", "start": "2027-01-01T09:00", "remind_before": []int{60},
				"repeat": args{"freq": "daily", "count": 3}})
			w.SetClock("2027-01-02 08:00")
			tick(w)
			var notice string
			w.Must(w.Pool.QueryRow(context.Background(), `SELECT id::text FROM notices WHERE state='sent' AND occurrence='2027-01-02T09:00'`).Scan(&notice))
			famtest.Do[any](w, "adam", "notice_confirm", args{"id": notice, "action": "snooze15"})
			famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "occurrence": "2027-01-02T09:00",
				"scope": scope, "title": "Zkouška"})
			var waiting string
			w.Must(w.Pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(o.title, ' '), '') FROM notices n JOIN objects o ON o.id=n.object_id
				WHERE n.state='planned' AND n.key='snooze'`).Scan(&waiting))
			if waiting != "Zkouška" {
				t.Errorf("waiting for %q", waiting)
			}
		})
	}
}
