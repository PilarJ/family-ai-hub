package calendar_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// G3: when the clocks go back, 02:30 is read twice. A task moved from one to
// the other has moved, although the form shows the same time.
func TestBlockedTimeTellsTheTwoAutumnReadingsApart(t *testing.T) {
	w := famtest.New(t, catalog)
	const summer, winter = "2027-10-31T02:30:00+02:00", "2027-10-31T02:30:00+01:00"
	job := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Noční směna", "due": summer})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": job.ID, "version": job.Version, "due": winter})
	form := args{"todo_id": job.ID, "start": "2027-10-31T02:30", "shown_due": summer}
	w.Refused("adam", "event_create", form, domain.ErrStateConflict)
	form["start"] = summer // I5: a client may write the offset here too
	w.Refused("adam", "event_create", form, domain.ErrStateConflict)
	form["start"] = "2027-10-31T01:30:00+01:00" // the same moment
	w.Refused("adam", "event_create", form, domain.ErrStateConflict)
	form["start"] = " 2027-10-31 02:30 " // another way to write it
	w.Refused("adam", "event_create", form, domain.ErrStateConflict)
	// K4: the same clock in another zone is a term of its own.
	other := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Hovor", "due": "2027-01-03T17:00:00+01:00"})
	call := famtest.Do[calendar.Saved](w, "adam", "event_create", args{"todo_id": other.ID, "start": "2027-01-03T17:00", "time_zone": "UTC",
		"shown_due": "2027-01-03T17:00:00+01:00"})
	if call.StartAt == nil || call.StartAt.UTC().Format("15:04") != "17:00" {
		t.Errorf("start in UTC: %v", call.StartAt)
	}
	form["start"], form["shown_due"] = "2027-10-31T02:30", winter
	ev := famtest.Do[calendar.Saved](w, "adam", "event_create", form)
	want, err := time.Parse(time.RFC3339, winter)
	w.Must(err)
	if ev.StartAt == nil || !ev.StartAt.Equal(want) {
		t.Errorf("start %v, want %v", ev.StartAt, want)
	}
}

// G8: a series too dense to be unfolded is not shown in part as if it were all.
func TestDenseSeriesIsNotPassedOffAsWhole(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Hustá", "start": "2027-01-01T00:00", "repeat": args{"freq": "daily"}})
	var keys []string
	for i := range 10001 {
		day := 1 + i/1440
		keys = append(keys, fmt.Sprintf("2027-01-%02dT%02d:%02d", day, i%1440/60, i%60))
	}
	_, err := w.Pool.Exec(context.Background(), `UPDATE events SET rdates=$2 WHERE object_id=$1`, ev.ID, keys)
	w.Must(err)
	w.Refused("adam", "event_list", args{"from": "2027-01-01", "days": 14}, domain.ErrInvalid)

	// I6: a day between the dense ones is whole.
	keys = keys[:0]
	for i := range 11000 {
		day := []int{4, 5, 6, 7, 9, 10, 11, 12}[i/1440]
		keys = append(keys, fmt.Sprintf("2027-01-%02dT%02d:%02d", day, i%1440/60, i%60))
	}
	_, err = w.Pool.Exec(context.Background(), `UPDATE events SET rdates=$2, minutes=0 WHERE object_id=$1`, ev.ID, keys)
	w.Must(err)
	if list := famtest.Do[calendar.List](w, "adam", "event_list", args{"from": "2027-01-08", "days": 1}).Items; len(list) != 1 {
		t.Errorf("the day between: %+v", list)
	}
}
