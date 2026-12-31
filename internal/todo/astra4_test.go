package todo_test

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// Z52, Z53: a reminder put off is the recipient's decision: it lasts while the
// task and the recipient do, and one moment is told once.
func TestPutOffReminderAfterAChangeOfTheTask(t *testing.T) {
	for _, c := range []struct {
		name   string
		create famtest.Args
		change famtest.Args
	}{
		{"the term moved to the same moment",
			famtest.Args{"title": "Koš", "due": "2027-01-02T22:00"}, famtest.Args{"due": "2027-01-02T22:15"}},
		{"a task of a day renamed",
			famtest.Args{"title": "Koš", "due": "2027-01-02"}, famtest.Args{"title": "Popelnice"}},
		{"a task without a term renamed", famtest.Args{"title": "Koš"}, famtest.Args{"title": "Popelnice"}},
		{"the reminders taken off",
			famtest.Args{"title": "Koš", "due": "2027-01-02T23:00"}, famtest.Args{"remind_before": []int{}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, modules.Catalog)
			w.SetClock("2027-01-02 21:00")
			tk := famtest.Do[todo.Todo](w, "adam", "todo_create", c.create)
			famtest.Do[todo.Saved](w, "adam", "todo_snooze", famtest.Args{"id": tk.ID, "until": "22:15"})
			c.change["id"] = tk.ID
			c.change["version"] = famtest.Do[todo.Todo](w, "adam", "todo_get", famtest.Args{"id": tk.ID}).Version
			famtest.Do[todo.Saved](w, "adam", "todo_update", c.change)
			w.SetClock("2027-01-02 22:15")
			w.Advance(12345 * time.Millisecond)
			w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
			var told int
			w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM notices n JOIN deliveries d ON d.notice_id=n.id
				WHERE n.object_id=$1 AND d.channel='hub' AND d.state='sent'`, tk.ID).Scan(&told))
			if told != 1 {
				t.Errorf("told %d times", told)
			}
		})
	}
}
