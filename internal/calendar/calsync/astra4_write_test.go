package calsync

import (
	"bytes"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

func gTime2027(local string) *gTime {
	return &gTime{DateTime: local + "+01:00", TimeZone: "Europe/Prague"}
}

// googleLesson is a Google series in the Hub, both ways.
func googleLesson(t *testing.T, recurrence ...string) (*fakeGoogle, hub, *hooked) {
	t.Helper()
	g := newGoogle()
	g.set(gEvent{ID: "s", Summary: "Kroužek", Start: gTime2027("2027-01-07T17:00:00"), End: gTime2027("2027-01-07T18:00:00"), Recurrence: recurrence})
	h, front := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	return g, h, front
}

func (h hub) conflictList() []Conflict {
	h.T.Helper()
	list, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	return list
}

// keepHubs decides the one conflict for the Hub and lets two runs pass.
func (h hub) keepHubs() {
	h.T.Helper()
	list := h.conflictList()
	if len(list) != 1 {
		h.T.Fatalf("conflicts: %+v", list)
	}
	h.Must(h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, true, list[0].Seen))
	h.sync()
	h.sync()
}

// Z49: an occurrence moved here and cancelled over there is there again once the
// Hub's version is kept.
func TestGoogleKeepingAMovedOccurrenceRestoresIt(t *testing.T) {
	g, h, _ := googleLesson(t, "RRULE:FREQ=WEEKLY;COUNT=3")
	list := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-14", "days": 1}).Items
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": list[0].ID, "version": list[0].Version,
		"scope": "this", "occurrence": list[0].Occurrence, "start": "2027-01-14T19:00"})
	g.set(gEvent{ID: "s_20270114T160000Z", SeriesID: "s", Original: gTime2027("2027-01-14T17:00:00"), Status: "cancelled"})
	h.sync()
	h.keepHubs()
	g.mu.Lock()
	e := *g.events["s_20270114T160000Z"]
	g.mu.Unlock()
	if e.Status != "confirmed" || e.Start == nil || e.Start.DateTime != "2027-01-14T19:00:00+01:00" {
		t.Errorf("over there: %s %+v", e.Status, e.Start)
	}
	if left := h.conflictList(); len(left) != 0 {
		t.Errorf("open: %+v", left)
	}
}

// Z50: keeping the single event over a series made of it over there ends the
// repeating.
func TestGoogleKeepingASingleEventEndsTheSeries(t *testing.T) {
	g, h, _ := googleLesson(t)
	ev := h.find("Kroužek")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "place": "Škola"})
	g.mu.Lock()
	master := *g.events["s"]
	g.mu.Unlock()
	master.Recurrence = []string{"RRULE:FREQ=WEEKLY;COUNT=5"}
	g.set(master)
	h.sync()
	h.keepHubs()
	g.mu.Lock()
	e := *g.events["s"]
	g.mu.Unlock()
	if len(e.Recurrence) != 0 {
		t.Errorf("over there it still repeats: %v", e.Recurrence)
	}
	if got := h.events("2027-01-01", 62); len(got) != 1 {
		t.Errorf("here: %v", got)
	}
}

// What is read back after a write and says something else is not taken for
// done: a person is asked, and nothing is written again on its own.
func TestWriteReadBackDifferentIsAConflict(t *testing.T) {
	g, h, front := googleLesson(t)
	writes := 0
	front.set(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch {
			writes++
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte("Hala"), []byte("hala"), 1)))
		}
		return false
	})
	ev := h.find("Kroužek")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "place": "Hala"})
	for range 3 {
		h.sync()
	}
	list := h.conflictList()
	if len(list) != 1 || list[0].Hub.Place != "Hala" || list[0].Remote.Place != "hala" || writes != 1 {
		t.Fatalf("%d writes, conflicts %+v", writes, list)
	}
	h.Must(h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, false, list[0].Seen))
	h.sync()
	g.mu.Lock()
	place := g.events["s"].Location
	g.mu.Unlock()
	if got := h.find("Kroužek").Place; got != "hala" || place != "hala" || len(h.conflictList()) != 0 {
		t.Errorf("here %q, there %q", got, place)
	}
}

// The same for a CalDAV server that keeps another text than it was given and
// says so only by sending no tag.
func TestCalDAVReadBackDifferentIsAConflict(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", single2027("a@x", "Kroužek", "20270107"))
	h, front := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	front.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPut {
			return false
		}
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(bytes.Replace(body, []byte("Hala"), []byte("hala"), 1)))
		rec := httptest.NewRecorder()
		dav.ServeHTTP(rec, r)
		header := rec.Header().Clone()
		header.Del("ETag")
		maps.Copy(w.Header(), header)
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
		return true
	})
	ev := h.find("Kroužek")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "place": "Hala"})
	h.sync()
	h.sync()
	list := h.conflictList()
	if len(list) != 1 || list[0].Remote.Place != "hala" {
		t.Errorf("conflicts %+v", list)
	}
}

// One event of an impossible year leaves the others alone.
func TestImpossibleYearLeavesTheRest(t *testing.T) {
	for name, odd := range map[string]string{
		"year one":            block("UID:odd@x", "DTSTART;VALUE=DATE:00010101", "SUMMARY:Zvláštní"),
		"year one, with time": block("UID:odd@x", "DTSTART;TZID=Europe/Prague:00010101T000000", "DTEND;TZID=Europe/Prague:00010101T010000", "SUMMARY:Zvláštní"),
		"birthday of no year": block("UID:odd@x", "DTSTART;VALUE=DATE:16040229", "SUMMARY:Zvláštní", "RRULE:FREQ=YEARLY"),
		"last day":            block("UID:odd@x", "DTSTART;VALUE=DATE:99991231", "DTEND;VALUE=DATE:99991231", "SUMMARY:Zvláštní"),
		"last hour":           block("UID:odd@x", "DTSTART:99991231T233000Z", "DTEND:99991231T235900Z", "SUMMARY:Zvláštní"),
		"changed occurrence": block("UID:odd@x", "DTSTART;TZID=Europe/Prague:20270110T170000", "DTEND;TZID=Europe/Prague:20270110T180000", "SUMMARY:Zvláštní", "RRULE:FREQ=WEEKLY;COUNT=4") +
			block("UID:odd@x", "RECURRENCE-ID;TZID=Europe/Prague:20270117T170000", "DTSTART;TZID=Europe/Prague:00010101T000000", "DTEND;TZID=Europe/Prague:00010101T010000", "SUMMARY:Zvláštní"),
	} {
		t.Run(name, func(t *testing.T) {
			feed := &fakeFeed{}
			feed.set(vcal(odd, block("UID:a@x", "DTSTART:20270112T090000Z", "DTEND:20270112T100000Z", "SUMMARY:Akce")), 0)
			server := httptest.NewServer(feed)
			defer server.Close()
			h := connect(t, NewAccount{Provider: ICS, URL: server.URL + "/a.ics", AllowPrivate: true})
			h.sync()
			h.Advance(fullAge)
			h.sync()
			if got := h.events("2027-01-12", 1); len(got) != 1 {
				t.Errorf("events: %v", got)
			}
		})
	}
}
