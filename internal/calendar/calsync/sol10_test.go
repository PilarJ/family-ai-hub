package calsync

import (
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

type lesson struct {
	hub
	g      *fakeGoogle
	front  *hooked
	series calendar.Saved
	part   gEvent // the second occurrence as an exception over there
}

// newLesson is a weekly series made here, with preparation, synchronised.
func newLesson(t *testing.T, extra famtest.Args) lesson {
	t.Helper()
	g, h, front := googleLesson(t)
	in := famtest.Args{"title": "Kroužek", "start": "2027-01-07T17:00", "calendar": h.cal, "prepare": true,
		"repeat": famtest.Args{"freq": "weekly", "count": 3}}
	for k, v := range extra {
		in[k] = v
	}
	l := lesson{hub: h, g: g, front: front}
	h.SetClock("2027-01-12 08:00")
	l.series = famtest.Do[calendar.Saved](h.World, "adam", "event_create", in)
	h.sync()
	var id string
	g.mu.Lock()
	for k, e := range g.events {
		if e.Summary == "Kroužek" && e.Recurrence != nil {
			id = k
		}
	}
	g.mu.Unlock()
	m := g.get(id)
	l.part = gEvent{ID: m.ID + "_20270114T160000Z", SeriesID: m.ID, ICalUID: m.ICalUID, Summary: "Kroužek",
		Original: gTime2027("2027-01-14T17:00:00"), Start: gTime2027("2027-01-14T17:00:00"), End: gTime2027("2027-01-14T18:00:00")}
	return l
}

func (l lesson) second() calendar.Event {
	l.T.Helper()
	items := famtest.Do[calendar.List](l.World, "adam", "event_list", famtest.Args{"from": "2027-01-14", "days": 1, "calendar": l.cal}).Items
	items = slices.DeleteFunc(items, func(e calendar.Event) bool { return e.Status != calendar.Active })
	if len(items) != 1 {
		l.T.Fatalf("on the day: %+v", items)
	}
	return items[0]
}

func (l lesson) own(minutes int) {
	l.T.Helper()
	ev := l.second()
	a := famtest.Args{"id": ev.ID, "version": ev.Version, "remind_before": []int{minutes}}
	if ev.SeriesID == "" {
		a["scope"], a["occurrence"] = "this", ev.Occurrence
	}
	famtest.Do[calendar.Saved](l.World, "adam", "event_update", a)
	l.sync()
}

// planned are the times of the reminders waiting for the second occurrence.
func (l lesson) planned() (out []string) {
	l.T.Helper()
	rows, err := l.Pool.Query(ctx, `SELECT DISTINCT to_char(at AT TIME ZONE 'Europe/Prague', 'DD HH24:MI') FROM notices
		WHERE kind='event' AND state='planned' AND key<>'snooze' AND occurrence LIKE '2027-01-14%' ORDER BY 1`)
	l.Must(err)
	for rows.Next() {
		var s string
		l.Must(rows.Scan(&s))
		out = append(out, s)
	}
	l.Must(rows.Err())
	return out
}

func (l lesson) prepared() (out []todo.Todo) {
	l.T.Helper()
	for _, x := range famtest.Do[todo.List](l.World, "adam", "todo_list", famtest.Args{"view": "all", "limit": 100}).Items {
		if x.DueDate != nil && x.DueDate.String() == "2027-01-13" && x.Status != todo.Cancelled {
			out = append(out, x)
		}
	}
	return out
}

func wholeDay(e gEvent) gEvent {
	e.Start, e.End = &gTime{Date: "2027-01-14"}, &gTime{Date: "2027-01-15"}
	return e
}

// S1: what was set for one occurrence is only held back while it is a whole day.
func TestOwnReminderSurvivesWholeDay(t *testing.T) {
	for name, series := range map[string][]int{"series without": {}, "series with another": {60}} {
		t.Run(name, func(t *testing.T) {
			l := newLesson(t, famtest.Args{"remind_before": series})
			l.own(15)
			l.g.set(wholeDay(l.part))
			l.sync()
			if got := l.planned(); len(got) != 0 {
				t.Errorf("whole day: %v", got)
			}
			l.g.set(l.part)
			l.sync()
			if got := l.planned(); !slices.Equal(got, []string{"14 16:45"}) {
				t.Errorf("timed again: %v", got)
			}
		})
	}
}

// S2: moved to another time, it is the same occurrence: what was put off and
// prepared goes on with it, also with the tasks away, and back to the series.
func TestMovedExceptionKeepsWhatItHas(t *testing.T) {
	for _, where := range []string{"here", "there"} {
		t.Run(where, func(t *testing.T) {
			l := newLesson(t, famtest.Args{"remind_before": []int{60}})
			l.own(30)
			l.SetClock("2027-01-13 08:00")
			before := l.prepared()
			if len(before) != 1 {
				t.Fatalf("prepared: %+v", before)
			}
			famtest.Do[any](l.World, "adam", "todo_complete", famtest.Args{"id": before[0].ID, "version": before[0].Version})
			l.SetClock("2027-01-14 16:30")
			l.Advance(12345 * time.Millisecond)
			l.Must((&notify.Worker{Runner: l.Runner}).Tick(ctx))
			var notice string
			l.Must(l.Pool.QueryRow(ctx, `SELECT id::text FROM notices WHERE kind='event' AND state='sent' AND occurrence='2027-01-14T17:00'`).Scan(&notice))
			famtest.Do[any](l.World, "adam", "notice_confirm", famtest.Args{"id": notice, "action": "snooze15"})
			l.Must(l.Runner.SetModule(ctx, l.IDs["adam"], "todo", false))
			if where == "here" {
				ev := l.second()
				famtest.Do[calendar.Saved](l.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "start": "2027-01-14T18:00"})
			} else {
				moved := l.part
				moved.Start, moved.End = gTime2027("2027-01-14T18:00:00"), gTime2027("2027-01-14T19:00:00")
				l.g.set(moved)
			}
			l.sync()
			var put int
			l.Must(l.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind='event' AND key='snooze' AND state='planned' AND occurrence='2027-01-14T18:00'`).Scan(&put))
			if put != 1 {
				t.Errorf("put off: %d", put)
			}
			// Over there the exception is taken back.
			back := l.part
			back.Status = "confirmed"
			l.g.set(back)
			l.sync()
			l.Must(l.Runner.SetModule(ctx, l.IDs["adam"], "todo", true))
			ev := l.second()
			famtest.Do[calendar.Saved](l.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "scope": "this",
				"occurrence": ev.Occurrence, "note": "x"})
			if after := l.prepared(); len(after) != 1 || after[0].ID != before[0].ID {
				t.Errorf("prepared: %+v", after)
			}
		})
	}
}

// S3: cancelled and taken back, the occurrence has what it had.
func TestCancelledAndRestoredOccurrence(t *testing.T) {
	for _, plain := range []bool{false, true} {
		for _, done := range []bool{false, true} {
			name := "restored as an exception"
			if plain {
				name = "restored as the series has it"
			}
			if done {
				name += ", prepared"
			}
			t.Run(name, func(t *testing.T) {
				l := newLesson(t, famtest.Args{"remind_before": []int{60}})
				l.own(15)
				first := l.second()
				before := l.prepared()
				if len(before) != 1 {
					t.Fatalf("prepared: %+v", before)
				}
				if done {
					famtest.Do[any](l.World, "adam", "todo_complete", famtest.Args{"id": before[0].ID, "version": before[0].Version})
				}
				gone := l.part
				gone.Status = "cancelled"
				l.g.set(gone)
				l.sync()
				if got := l.planned(); len(got) != 0 {
					t.Errorf("cancelled: %v", got)
				}
				if left := l.prepared(); !done && len(left) != 0 {
					t.Errorf("cancelled, still to prepare: %+v", left)
				}
				back := l.part
				if plain {
					// Over there the exception is gone altogether.
					l.g.mu.Lock()
					delete(l.g.events, back.ID)
					master := *l.g.events[back.SeriesID]
					l.g.mu.Unlock()
					master.Location = "Hala"
					l.g.set(master)
				} else {
					back.Summary = "Koncert"
					l.g.set(back)
				}
				l.sync()
				l.sync()
				if got := l.planned(); !slices.Equal(got, []string{"14 16:45"}) {
					t.Errorf("restored: %v", got)
				}
				if now := l.second(); now.ID != first.ID {
					t.Errorf("another record: %s, was %s", now.ID, first.ID)
				}
				after := l.prepared()
				if len(after) != 1 || done && after[0].ID != before[0].ID {
					t.Errorf("prepared: %+v", after)
				}
			})
		}
	}
}

// S17: a run put off says nothing about how the connection fares.
func TestPutOffRunKeepsTheOutcome(t *testing.T) {
	g, h, front := googleLesson(t)
	h.sayHala("Kroužek")
	front.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPatch {
			return false
		}
		w.WriteHeader(http.StatusPreconditionFailed)
		return true
	})
	state := func() (out [3]string) {
		h.Must(h.Pool.QueryRow(ctx, `SELECT last_error, coalesce(last_success::text,''), coalesce(failing_since::text,'')
			FROM cal_bindings WHERE id=$1`, h.binding).Scan(&out[0], &out[1], &out[2]))
		return out
	}
	h.Advance(time.Minute)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("run: %v", err)
	}
	before := state()
	// A change over there to read, while a message is on its way.
	g.set(g.get("s"))
	sending, err := h.Pool.Begin(ctx)
	h.Must(err)
	defer func() { _ = sending.Rollback(ctx) }()
	h.Must(ops.HoldSends(ctx, sending))
	h.Advance(time.Minute)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, errBusy) {
		t.Fatalf("run: %v", err)
	}
	if after := state(); after != before {
		t.Errorf("outcome %q, was %q", after, before)
	}
}
