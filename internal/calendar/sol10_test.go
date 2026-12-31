package calendar_test

import (
	"context"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/identity"
	"familyhub/internal/todo"
)

// S4: taking away who is reminded by default does not leave their preparations
// behind.
func TestPreparationCleanedUpWithoutDefaultRecipient(t *testing.T) {
	for _, how := range []string{"cancel", "move"} {
		w := famtest.New(t, catalog)
		w.SetClock("2027-01-05 08:00")
		ev := create(w, "bara", args{"title": "Trénink", "start": "2027-01-07T17:00", "space": "family", "prepare": true,
			"repeat": args{"freq": "weekly", "count": 3}})
		one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version,
			"scope": "this", "occurrence": "2027-01-07T17:00", "place": "Hala"})
		open := func() (out []string) {
			for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", args{"about": one.ID}).Items {
				if x.Status == todo.Open {
					out = append(out, x.Due)
				}
			}
			return out
		}
		before := open()
		if len(before) != 1 {
			t.Fatalf("prepared: %v", before)
		}
		w.Must(identity.New(w.Pool).SetPrincipalStatus(context.Background(), nil, "bara", "disabled"))
		if how == "cancel" {
			famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": one.ID, "version": one.Version})
		} else {
			famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": one.ID, "version": one.Version, "start": "2027-01-09T17:00"})
		}
		var left, stale int
		w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE t.status='open' AND t.due_date='2027-01-06'),
			count(*) FILTER (WHERE t.status='open' AND t.due_date='2027-01-06') FROM todos t JOIN objects o ON o.id=t.object_id
			WHERE o.title='Příprava: Trénink' AND o.deleted_at IS NULL`).Scan(&left, &stale))
		if left != 0 {
			t.Errorf("%s: %d preparations left for the old day", how, left)
		}
	}
}

// S5: an occurrence that has its own record is read as that record, and written
// only by one who has seen it.
func TestOccurrenceWithItsOwnRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Trénink", "start": "2027-01-07T17:00", "space": "family",
		"repeat": args{"freq": "weekly", "count": 4}})
	famtest.Do[calendar.Saved](w, "adam", "event_get", args{"id": ev.ID, "occurrence": "2027-01-14T17:00"})
	one := famtest.Do[calendar.Saved](w, "bara", "event_update", args{"id": ev.ID, "version": ev.Version,
		"scope": "this", "occurrence": "2027-01-14T17:00", "place": "Hala"})
	for _, op := range []string{"event_update", "event_cancel"} {
		a := args{"id": ev.ID, "version": famtest.Do[calendar.Saved](w, "adam", "event_get", args{"id": ev.ID}).Version,
			"scope": "this", "occurrence": "2027-01-14T17:00"}
		if op == "event_update" {
			a["place"] = "Jinde"
		}
		w.Refused("adam", op, a, domain.ErrVersionConflict)
	}
	got := famtest.Do[calendar.Saved](w, "adam", "event_get", args{"id": ev.ID, "occurrence": "2027-01-14T17:00"})
	if got.ID != one.ID || got.Version != one.Version || got.Place != "Hala" || got.Occurrence != "2027-01-14T17:00" {
		t.Errorf("read through the series: %s v%d %q %q", got.ID, got.Version, got.Place, got.Occurrence)
	}
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": got.ID, "version": got.Version, "place": "Jinde"})
}

// S6: a whole day of the same date is another term than a time on it.
func TestMoveTaskToWholeDayOfSameDate(t *testing.T) {
	w := famtest.New(t, catalog)
	task := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Daně", "due": "2027-01-02T10:00", "remind_before": []int{60}})
	ev := create(w, "adam", args{"todo_id": task.ID})
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "start": "2027-01-02", "move_task": true})
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": task.ID})
	if got.DueAt != nil || got.DueDate == nil || got.DueDate.String() != "2027-01-02" {
		t.Errorf("task keeps %q", got.Due)
	}
}
