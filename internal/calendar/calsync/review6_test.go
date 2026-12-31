package calsync

// Faults found by the sixth review.

import (
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// waits fails when done closes before anybody waits for a lock.
func (h hub) waits(done <-chan struct{}) {
	h.T.Helper()
	for range 500 {
		select {
		case <-done:
			h.T.Fatal("confirmed while a write was under way")
		default:
		}
		var have int
		h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&have))
		if have > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.T.Fatal("nobody waited")
}

// H1: a lease that runs out during a write is not taken over before the write is
// over and remembered, so the event is made once.
func TestNoTakeOverDuringAWrite(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T) (hub, *hooked, func() int){
		"caldav": func(t *testing.T) (hub, *hooked, func() int) {
			dav := newDAV()
			h, front := davHub(t, dav)
			return h, front, func() int { return len(dav.all()) }
		},
		"google": func(t *testing.T) (hub, *hooked, func() int) {
			g := newGoogle()
			h, front := googleHub(t, g)
			return h, front, func() int {
				g.mu.Lock()
				defer g.mu.Unlock()
				return len(g.events)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, front, there := setup(t)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Zubař", "start": "2027-01-05T09:00", "calendar": h.cal})
			// Only the first write is held; a second one has to get through.
			entered, gate := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			var held atomic.Bool
			front.set(func(_ http.ResponseWriter, r *http.Request) bool {
				write := r.Method == http.MethodPut || r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events")
				if write && held.CompareAndSwap(false, true) {
					close(entered)
					<-gate
				}
				return false
			})
			done := make(chan struct{})
			go func() { _ = h.s.Sync(ctx, h.binding); close(done) }()
			wait(t, entered, "no write")
			h.Advance(leaseFor + time.Minute)
			h.sync()
			release()
			wait(t, done, "first run")
			front.set(nil)
			h.sync()
			h.sync()
			if n := there(); n != 1 || h.status().Conflicts != 0 {
				t.Errorf("%d events there, %d conflicts", n, h.status().Conflicts)
			}
		})
	}
}

// H2: a run asked for with the id in capitals holds the same lock.
func TestSyncInCapitalsHoldsTheSameLock(t *testing.T) {
	h, dav, front := writeHub(t)
	f, entered, release := hold(t, isPut)
	front.set(f)
	synced, withdrawn := make(chan struct{}), make(chan struct{})
	go func() { _ = h.s.Sync(ctx, strings.ToUpper(h.binding)); close(synced) }()
	wait(t, entered, "no write")
	var err error
	go func() { err = h.s.SetWrite(ctx, h.IDs["adam"], h.binding, false); close(withdrawn) }()
	h.waits(withdrawn)
	release()
	wait(t, withdrawn, "withdrawal")
	wait(t, synced, "sync")
	h.Must(err)
	if dav.puts != 1 {
		t.Errorf("%d writes", dav.puts)
	}
}

// H6 over CalDAV: times the person did not touch keep their seconds.
func TestCalDAVKeepsSecondsItDidNotChange(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270322T170030", "DTEND;TZID=Europe/Prague:20270322T180045",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=4"),
		block("UID:a@x", "RECURRENCE-ID;TZID=Europe/Prague:20270329T170030", "DTSTART;TZID=Europe/Prague:20270330T180015",
			"DTEND;TZID=Europe/Prague:20270330T190015", "SUMMARY:Jinak")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	h.sync()
	text := dav.get("a.ics")
	for _, want := range []string{"SUMMARY:Klavír", "DTSTART;TZID=Europe/Prague:20270322T170030", "DTEND;TZID=Europe/Prague:20270322T180045",
		"RECURRENCE-ID;TZID=Europe/Prague:20270329T170030", "DTSTART;TZID=Europe/Prague:20270330T180015"} {
		if !strings.Contains(text, want) {
			t.Errorf("written back without %s:\n%s", want, text)
		}
	}
}

// An occurrence is found on the other side by the exact start of its series: a
// change or a cancellation of one names it with the seconds the Hub leaves out.
func TestCalDAVNamesAnOccurrenceWithItsSeconds(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270322T170030", "DTEND;TZID=Europe/Prague:20270322T180030",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=4")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	events := func() []calendar.Event {
		return famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-03-22", "days": 28}).Items
	}
	list := events()
	if len(list) != 4 {
		t.Fatalf("occurrences: %+v", list)
	}
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": list[1].ID, "version": list[1].Version, "title": "Jinak",
		"scope": "this", "occurrence": list[1].Occurrence})
	third := events()[2]
	famtest.Do[any](h.World, "adam", "event_cancel", famtest.Args{"id": third.ID, "version": third.Version, "scope": "this", "occurrence": third.Occurrence})
	h.sync()
	text := dav.get("a.ics")
	for _, want := range []string{"DTSTART;TZID=Europe/Prague:20270322T170030", "RECURRENCE-ID;TZID=Europe/Prague:20270329T170030",
		"DTSTART;TZID=Europe/Prague:20270329T170030", "DTEND;TZID=Europe/Prague:20270329T180030", "EXDATE;TZID=Europe/Prague:20270405T170030"} {
		if !strings.Contains(text, want) {
			t.Errorf("written without %s:\n%s", want, text)
		}
	}
}

// lines of an object that name moments of occurrences.
func lines(text string) string {
	var out []string
	for l := range strings.Lines(text) {
		for _, name := range []string{"DTSTART;TZID", "DTSTART:", "DTEND", "DURATION", "RDATE", "EXDATE", "RECURRENCE-ID"} {
			if strings.HasPrefix(l, name) {
				out = append(out, strings.TrimSpace(l))
			}
		}
	}
	return strings.Join(out, "\n")
}

// occurrences of the lesson, changed one at a time.
func (h hub) lesson(i int) calendar.Event {
	h.T.Helper()
	list := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-03-22", "days": 28}).Items
	if len(list) <= i {
		h.T.Fatalf("occurrences: %+v", list)
	}
	return list[i]
}

func (h hub) retitle(i int, title string) {
	h.T.Helper()
	ev := h.lesson(i)
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": title,
		"scope": "this", "occurrence": ev.Occurrence})
}

func (h hub) drop(i int) {
	h.T.Helper()
	ev := h.lesson(i)
	famtest.Do[any](h.World, "adam", "event_cancel", famtest.Args{"id": ev.ID, "version": ev.Version, "scope": "this", "occurrence": ev.Occurrence})
}

// I3: an added date keeps its own seconds, also where it is changed or
// cancelled; the others have those of the start of the series.
func TestCalDAVKeepsSecondsOfAddedDates(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270322T170030", "DTEND;TZID=Europe/Prague:20270322T180030",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=3", "RDATE;TZID=Europe/Prague:20270325T170000,20270401T170015")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	// 22nd, 25th (added), 29th, 1st (added), 5th
	h.retitle(1, "Navíc")
	h.drop(3)
	h.drop(2)
	h.sync()
	got := lines(dav.get("a.ics"))
	for _, want := range []string{"RDATE;TZID=Europe/Prague:20270325T170000,20270401T170015", "RECURRENCE-ID;TZID=Europe/Prague:20270325T170000",
		"DTSTART;TZID=Europe/Prague:20270325T170000", "DTEND;TZID=Europe/Prague:20270325T180000",
		"EXDATE;TZID=Europe/Prague:20270401T170015,20270329T170030"} {
		if !strings.Contains(got, want) {
			t.Errorf("written without %s:\n%s", want, got)
		}
	}
	// A series moved by the person has its old seconds nowhere.
	ev := h.lesson(0)
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
		"start": "2027-03-22T18:00", "end": "2027-03-22T19:00", "scope": "all"})
	h.sync()
	for l := range strings.Lines(lines(dav.get("a.ics"))) {
		_, values, _ := strings.Cut(strings.TrimSpace(l), ":")
		for v := range strings.SplitSeq(values, ",") {
			if strings.HasPrefix(l, "DTSTART;TZID=Europe/Prague:20270322") && !strings.HasSuffix(v, "T180000") {
				t.Errorf("moved: %s", l)
			}
		}
	}
}

// I4: the length of a series said as DURATION is as exact as one said by DTEND.
func TestCalDAVKeepsTheLengthSaidAsDuration(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270322T170030", "DURATION:PT1H30S",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=3")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.retitle(1, "Jinak")
	h.sync()
	got := lines(dav.get("a.ics"))
	for _, want := range []string{"DURATION:PT1H30S", "DTSTART;TZID=Europe/Prague:20270329T170030", "DTEND;TZID=Europe/Prague:20270329T180100"} {
		if !strings.Contains(got, want) {
			t.Errorf("written without %s:\n%s", want, got)
		}
	}
}

// An occurrence the other side moved by less than a minute stays there.
func TestCalDAVKeepsAnOccurrenceMovedBySeconds(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270322T170030", "DTEND;TZID=Europe/Prague:20270322T180030",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=3"),
		block("UID:a@x", "RECURRENCE-ID;TZID=Europe/Prague:20270329T170030", "DTSTART;TZID=Europe/Prague:20270329T170000",
			"DTEND;TZID=Europe/Prague:20270329T180000", "SUMMARY:Dřív")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	h.sync()
	if got := lines(dav.get("a.ics")); !strings.Contains(got, "DTSTART;TZID=Europe/Prague:20270329T170000") {
		t.Errorf("moved:\n%s", got)
	}
}

// The cancellation of an occurrence reaches Google also for a series with
// seconds: the dates of its repetition are written with them.
func TestGoogleCancelsInASeriesWithSeconds(t *testing.T) {
	g := newGoogle()
	g.set(gEvent{ID: "lekce", Summary: "Lekce", Start: &gTime{DateTime: "2027-03-22T17:00:30+01:00", TimeZone: "Europe/Prague"},
		End: &gTime{DateTime: "2027-03-22T18:00:30+01:00", TimeZone: "Europe/Prague"}, Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4"}})
	h, _ := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.drop(1)
	h.sync()
	g.mu.Lock()
	defer g.mu.Unlock()
	if got := strings.Join(g.events["lekce"].Recurrence, "\n"); !strings.Contains(got, "EXDATE;TZID=Europe/Prague:20270329T170030") {
		t.Errorf("written:\n%s", got)
	}
}
