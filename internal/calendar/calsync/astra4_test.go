package calsync

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Keeping the Hub's version also takes back what only the other side did to
// single occurrences: nothing may differ afterwards without a conflict.
func TestGoogleKeepingTheHubsSeriesTakesBackOccurrences(t *testing.T) {
	g := newGoogle()
	at := func(local string) *gTime { return &gTime{DateTime: local + "+01:00", TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "s", Summary: "Lekce", Start: at("2027-01-07T17:00:00"), End: at("2027-01-07T18:00:00"),
		Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4"}})
	h, _ := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	want := h.events("2027-01-01", 31)
	// Over there one occurrence is renamed and another cancelled, here the whole
	// series gets a place.
	g.set(gEvent{ID: "s_20270114T160000Z", SeriesID: "s", Original: at("2027-01-14T17:00:00"), Summary: "Jinak",
		Start: at("2027-01-14T19:00:00"), End: at("2027-01-14T20:00:00")})
	g.set(gEvent{ID: "s_20270121T160000Z", SeriesID: "s", Original: at("2027-01-21T17:00:00"), Status: "cancelled"})
	ev := h.find("Lekce")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
		"scope": "all", "occurrence": ev.Occurrence, "place": "Hala"})
	h.sync()
	list, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	if len(list) != 1 {
		t.Fatalf("conflicts: %+v", list)
	}
	h.Must(h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, true, list[0].Seen))
	h.sync()
	h.sync()
	for id, start := range map[string]string{"s_20270114T160000Z": "2027-01-14T17:00:00+01:00", "s_20270121T160000Z": "2027-01-21T17:00:00+01:00"} {
		g.mu.Lock()
		e := *g.events[id]
		g.mu.Unlock()
		if e.Status != "confirmed" || e.Summary != "Lekce" || e.Start == nil || e.Start.DateTime != start {
			t.Errorf("%s over there: %s %q %+v", id, e.Status, e.Summary, e.Start)
		}
	}
	if got := h.events("2027-01-01", 31); !slices.Equal(got, want) {
		t.Errorf("here: %v, want %v", got, want)
	}
	// Another occurrence changes over there afterwards. What Google still keeps
	// of the two says nothing of its own, so neither becomes a changed
	// occurrence here and both go on following the series.
	g.set(gEvent{ID: "s_20270128T160000Z", SeriesID: "s", Original: at("2027-01-28T17:00:00"), Summary: "Poslední", Location: "Hala",
		Start: at("2027-01-28T17:00:00"), End: at("2027-01-28T18:00:00")})
	h.sync()
	var changed int
	h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE master_id IS NOT NULL`).Scan(&changed))
	if changed != 1 {
		t.Errorf("%d changed occurrences", changed)
	}
}

// A series shortened here leaves no changed occurrence behind over there, which
// would come back as an occurrence the series does not have.
func TestGoogleShortenedSeriesLeavesNoOccurrence(t *testing.T) {
	g := newGoogle()
	at := func(local string) *gTime { return &gTime{DateTime: local + "+01:00", TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "s", Summary: "Lekce", Start: at("2027-01-07T17:00:00"), End: at("2027-01-07T18:00:00"),
		Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=3"}})
	g.set(gEvent{ID: "s_20270121T160000Z", SeriesID: "s", Original: at("2027-01-21T17:00:00"), Summary: "Poslední",
		Start: at("2027-01-21T17:00:00"), End: at("2027-01-21T18:00:00")})
	h, _ := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	list := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-21", "days": 1}).Items
	series := famtest.Do[calendar.Event](h.World, "adam", "event_get", famtest.Args{"id": list[0].SeriesID})
	famtest.Do[any](h.World, "adam", "event_cancel", famtest.Args{"id": series.ID, "version": series.Version,
		"scope": "future", "occurrence": list[0].Occurrence})
	h.sync()
	// Anything that has the series read again.
	g.mu.Lock()
	master := *g.events["s"]
	g.mu.Unlock()
	master.Location = "Hala"
	g.set(master)
	h.sync()
	if got := h.events("2027-01-01", 31); len(got) != 2 {
		t.Errorf("here: %v", got)
	}
}

// An event cancelled here and kept as it is over there comes back as itself:
// what the Hub keeps for it stays with it.
func TestKeepingTheOtherVersionRevivesTheCancelledEvent(t *testing.T) {
	for _, taken := range []bool{false, true} {
		t.Run(fmt.Sprint("task blocked again ", taken), func(t *testing.T) {
			dav := newDAV()
			dav.put("kept.ics", single2027("kept@x", "Zůstává", "20270130"))
			h, _ := davHub(t, dav)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			task := famtest.Do[todo.Todo](h.World, "adam", "todo_create", famtest.Args{"title": "Plavky"})
			famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Plavání", "start": "2027-01-07T17:00",
				"calendar": h.cal, "todo_id": task.ID, "people": []string{"bara"}, "remind_before": []int{60}})
			h.sync()
			ev := h.find("Plavání")
			var file string
			dav.mu.Lock()
			for href, o := range dav.items {
				if strings.Contains(o.data, "Plavání") {
					file = strings.TrimPrefix(href, davCal)
				}
			}
			dav.mu.Unlock()
			famtest.Do[any](h.World, "adam", "event_cancel", famtest.Args{"id": ev.ID, "version": ev.Version})
			if taken {
				famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Jindy", "start": "2027-01-09T10:00",
					"calendar": h.cal, "todo_id": task.ID})
			}
			dav.put(file, strings.Replace(dav.get(file), "SUMMARY:Plavání", "SUMMARY:Plavání venku", 1))
			h.sync()
			list, err := h.s.Conflicts(ctx, h.IDs["adam"])
			h.Must(err)
			if len(list) != 1 {
				t.Fatalf("conflicts: %+v", list)
			}
			h.Must(h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, false, list[0].Seen))
			h.sync()
			back := h.find("Plavání venku")
			if back.ID != ev.ID || !slices.Equal(back.People, []string{"Bára"}) {
				t.Errorf("came back as %s concerning %v, was %s", back.ID, back.People, ev.ID)
			}
			// And it reminds again: cancelling had taken that away.
			var waiting int
			h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE object_id=$1 AND principal_id=$2 AND state='planned'`,
				back.ID, h.IDs["bara"].Principal.ID).Scan(&waiting))
			if waiting != 1 {
				t.Errorf("reminders waiting: %d", waiting)
			}
			if want := map[bool]string{false: task.ID, true: ""}[taken]; back.TodoID != want {
				t.Errorf("blocks %q, want %q", back.TodoID, want)
			}
		})
	}
}
