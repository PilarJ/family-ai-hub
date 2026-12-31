package calsync

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
)

// Z86: a whole day has no moment to be reminded before (what is set waits), also when an
// occurrence that had its own record becomes one over there; given a time
// again, it is reminded of like the series.
func TestOccurrenceTurnedWholeDay(t *testing.T) {
	g, h, _ := googleLesson(t)
	series := famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Kroužek", "start": "2027-01-07T17:00",
		"calendar": h.cal, "remind_before": []int{60}, "repeat": famtest.Args{"freq": "weekly", "count": 3}})
	h.sync()
	var lesson string
	g.mu.Lock()
	for id, e := range g.events {
		if e.Summary == "Kroužek" && e.Recurrence != nil {
			lesson = id
		}
	}
	g.mu.Unlock()
	m := g.get(lesson)
	part := gEvent{ID: m.ID + "_20270114T160000Z", SeriesID: m.ID, ICalUID: m.ICalUID, Summary: "Koncert",
		Original: gTime2027("2027-01-14T17:00:00"), Start: gTime2027("2027-01-14T17:00:00"), End: gTime2027("2027-01-14T18:00:00")}
	check := func(stage string, remind int, planned ...string) {
		h.sync()
		var got []int
		var id string
		h.Must(h.Pool.QueryRow(ctx, `SELECT object_id::text, remind_before FROM events WHERE master_id=$1`, series.ID).Scan(&id, &got))
		if len(got) != remind {
			t.Errorf("%s: reminded before by %v", stage, got)
		}
		var at []string
		rows, err := h.Pool.Query(ctx, `SELECT to_char(at AT TIME ZONE 'Europe/Prague', 'DD HH24:MI') FROM notices
			WHERE object_id=$1 AND state='planned' AND key<>'snooze' ORDER BY at`, id)
		h.Must(err)
		for rows.Next() {
			var s string
			h.Must(rows.Scan(&s))
			at = append(at, s)
		}
		if len(at) != len(planned) || len(at) == 1 && at[0] != planned[0] {
			t.Errorf("%s: planned %v, want %v", stage, at, planned)
		}
	}
	h.SetClock("2027-01-13 08:00")
	h.Must((&notify.Worker{Runner: h.Runner}).Tick(ctx))
	g.set(part)
	check("timed", 1, "14 16:00")
	h.Advance(12345 * time.Millisecond)
	whole := part
	whole.Start, whole.End = &gTime{Date: "2027-01-14"}, &gTime{Date: "2027-01-15"}
	g.set(whole)
	check("whole day", 1)
	h.Advance(12345 * time.Millisecond)
	g.set(part)
	check("timed again", 1, "14 16:00")
}

// Z94: a connection that has never succeeded says so too, an hour after it
// started to fail.
func TestNeverSucceededIsSaid(t *testing.T) {
	g := newGoogle()
	h, front := googleHub(t, g)
	g.set(gEvent{ID: "s", ICalUID: "s@g", Summary: "Kroužek", Start: gTime2027("2027-01-07T17:00:00"), End: gTime2027("2027-01-07T18:00:00")})
	front.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet {
			return false
		}
		w.WriteHeader(http.StatusPreconditionFailed)
		return true
	})
	said := func(want string) {
		t.Helper()
		if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrPrecondition) {
			t.Fatalf("run: %v", err)
		}
		if got := h.status().LastError; got != want {
			t.Errorf("at %v: %q, want %q", h.Clock(), got, want)
		}
	}
	said("")
	h.Advance(59*time.Minute + 12345*time.Millisecond)
	said("")
	h.Advance(2 * time.Minute)
	said(Message(ErrPrecondition))
}
