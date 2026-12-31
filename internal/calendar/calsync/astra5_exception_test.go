package calsync

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// exceptions are the changed occurrences the server holds, by their ids.
func (f *fakeGoogle) exceptions() (out []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, e := range f.events {
		if e.SeriesID != "" {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func (f *fakeGoogle) get(id string) gEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.events[id]
}

// laterBy moves the whole series over there, so that no occurrence starts when
// it did.
func laterBy(g *fakeGoogle, how string) {
	e := g.get("s")
	switch how {
	case "time":
		e.Start, e.End = gTime2027("2027-01-07T19:00:00"), gTime2027("2027-01-07T20:00:00")
	case "zone":
		e.Start = &gTime{DateTime: "2027-01-07T17:00:00-05:00", TimeZone: "America/New_York"}
		e.End = &gTime{DateTime: "2027-01-07T18:00:00-05:00", TimeZone: "America/New_York"}
	case "rule":
		e.Recurrence = []string{"RRULE:FREQ=WEEKLY;INTERVAL=2;COUNT=3"}
	case "single":
		e.Recurrence = nil
	}
	g.set(e)
}

// Seed 103: an occurrence is written only under the series it was taken from.
func TestGoogleExceptionUnderAChangedSeries(t *testing.T) {
	for _, how := range []string{"time", "zone", "rule", "single"} {
		for _, what := range []string{"moved", "cancelled", "renamed"} {
			// The series is written first, or only the occurrence is.
			for _, master := range []bool{true, false} {
				t.Run(fmt.Sprint(how, " ", what, " series written ", master), func(t *testing.T) {
					g, h, front := googleLesson(t, "RRULE:FREQ=WEEKLY;COUNT=4")
					change := func(occurrence string, more famtest.Args) {
						ev := h.find("Kroužek")
						args := famtest.Args{"id": ev.ID, "version": ev.Version, "scope": "this", "occurrence": occurrence}
						for k, v := range more {
							args[k] = v
						}
						op := "event_update"
						if len(more) == 0 {
							op = "event_cancel"
						}
						famtest.Do[any](h.World, "adam", op, args)
					}
					if master {
						change("2027-01-28T17:00", nil) // a date the series leaves out
					}
					switch what {
					case "moved":
						change("2027-01-14T17:00", famtest.Args{"start": "2027-01-15T10:00"})
					case "renamed":
						change("2027-01-14T17:00", famtest.Args{"title": "Koncert"})
					case "cancelled":
						change("2027-01-14T17:00", nil)
					}
					if !master && what == "cancelled" {
						t.Skip("a cancelled occurrence is a line of the series")
					}
					done := false
					front.set(func(_ http.ResponseWriter, r *http.Request) bool {
						if !done && (master && r.Method == http.MethodPatch && strings.HasSuffix(r.URL.Path, "/events/s") ||
							// Only the occurrence is written: the change comes right before it.
							!master && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/events/s_")) {
							if master {
								// after this request is served
								front.set(func(http.ResponseWriter, *http.Request) bool {
									if !done {
										done = true
										laterBy(g, how)
									}
									return false
								})
								return false
							}
							done = true
							laterBy(g, how)
						}
						return false
					})
					h.runFindingAChange()
					front.set(nil)
					if !done {
						t.Fatal("nothing changed meanwhile")
					}
					if got := g.exceptions(); len(got) != 0 {
						t.Errorf("written under a series that is not the one: %v", got)
					}
				})
			}
		}
	}
}

// An exception left behind by a change of the series, whoever made it, is no
// occurrence of it and is not shown as one.
func TestGoogleExceptionWithoutAnOccurrence(t *testing.T) {
	for _, how := range []string{"time", "zone", "rule", "single"} {
		t.Run(how, func(t *testing.T) {
			g, h, _ := googleLesson(t, "RRULE:FREQ=WEEKLY;COUNT=4")
			g.set(gEvent{ID: "s_20270114T160000Z", SeriesID: "s", ICalUID: "s@google.com", Summary: "Koncert",
				Original: gTime2027("2027-01-14T17:00:00"), Start: gTime2027("2027-01-15T10:00:00"), End: gTime2027("2027-01-15T11:00:00")})
			h.sync()
			if h.find("Koncert").Occurrence != "2027-01-14T17:00" {
				t.Fatalf("%+v", h.find("Koncert"))
			}
			laterBy(g, how)
			h.sync()
			list := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-01", "days": 62, "query": "Koncert"}).Items
			if len(list) != 0 {
				t.Errorf("shown: %+v", list)
			}
		})
	}
}

// A change over there that gets in the way of one run is not a failure of the
// connection: the next run sorts it out. One that goes on getting in the way is
// said.
func TestChangeMeanwhileIsNoConnectionError(t *testing.T) {
	g, h, front := googleLesson(t)
	h.sayHala("Kroužek")
	state := func() (failed string, succeeded time.Time) {
		h.Must(h.Pool.QueryRow(ctx, `SELECT last_error, last_success FROM cal_bindings WHERE id=$1`, h.binding).Scan(&failed, &succeeded))
		return failed, succeeded
	}
	_, before := state()
	// Somebody writes right before each of ours.
	meanwhile := func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch {
			g.set(g.get("s"))
		}
		return false
	}
	h.Advance(time.Minute)
	front.set(meanwhile)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("run: %v", err)
	}
	if failed, succeeded := state(); failed != "" || !succeeded.Equal(before) {
		t.Errorf("after one: %q, succeeded %v", failed, succeeded)
	}
	h.Advance(2 * time.Hour)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrPrecondition) {
		t.Fatalf("run: %v", err)
	}
	if failed, _ := state(); failed != Message(ErrPrecondition) {
		t.Errorf("going on for hours: %q", failed)
	}
	front.set(nil)
	h.sync()
	if failed, succeeded := state(); failed != "" || !succeeded.After(before) {
		t.Errorf("then: %q, succeeded %v", failed, succeeded)
	}
}
