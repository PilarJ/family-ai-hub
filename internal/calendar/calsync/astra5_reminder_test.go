package calsync

import (
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
)

// Seed 60: the reminder of an occurrence was said, and seconds later the other
// side gives that occurrence a record of its own, or takes it back.
func TestReminderOfAnOccurrenceChangedOverThere(t *testing.T) {
	for _, back := range []bool{false, true} {
		name := "changed"
		if back {
			name = "back as the series has it"
		}
		t.Run(name, func(t *testing.T) {
			g, h, _ := googleLesson(t, "RRULE:FREQ=WEEKLY;COUNT=3")
			ev := h.find("Kroužek")
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
				"scope": "all", "occurrence": ev.Occurrence, "remind_before": []int{60}})
			h.sync()
			part := gEvent{ID: "s_20270107T160000Z", SeriesID: "s", ICalUID: "s@google.com", Summary: "Koncert",
				Original: gTime2027("2027-01-07T17:00:00"), Start: gTime2027("2027-01-07T17:00:00"), End: gTime2027("2027-01-07T18:00:00")}
			if back {
				g.set(part)
				h.sync()
			}
			said := func() (n int) {
				h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE state='sent'`).Scan(&n))
				return n
			}
			tick := func() { h.Must((&notify.Worker{Runner: h.Runner}).Tick(ctx)) }
			h.SetClock("2027-01-07 16:00")
			h.Advance(12345 * time.Millisecond)
			tick()
			if said() != 1 {
				t.Fatalf("said %d times", said())
			}
			if back {
				part.Summary = "Kroužek"
			}
			g.set(part)
			h.Advance(12345 * time.Millisecond)
			h.sync()
			tick()
			tick()
			if said() != 1 {
				t.Errorf("said %d times", said())
			}
		})
	}
}
