package calsync

// Findings of the closing review.

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// Z1: an occurrence the other side moves keeps who it concerns, who picks up,
// its reminder and its preparation.
func TestMovedOccurrenceKeepsWhatTheSeriesHasHere(t *testing.T) {
	for _, side := range []string{"caldav", "google"} {
		t.Run(side, func(t *testing.T) {
			var h hub
			var move func()
			if side == "google" {
				g := newGoogle()
				at := func(v string) *gTime { return &gTime{DateTime: v, TimeZone: "Europe/Prague"} }
				g.set(gEvent{ID: "krouzek", Summary: "Kroužek", Start: at("2027-01-07T17:00:00+01:00"), End: at("2027-01-07T18:00:00+01:00"),
					Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=3"}})
				h, _ = googleHub(t, g)
				move = func() {
					g.set(gEvent{ID: "krouzek_20270114T160000Z", SeriesID: "krouzek", Summary: "Kroužek",
						Original: at("2027-01-14T17:00:00+01:00"), Start: at("2027-01-15T17:00:00+01:00"), End: at("2027-01-15T18:00:00+01:00")})
				}
			} else {
				dav := newDAV()
				master := block("UID:k@x", "DTSTART;TZID=Europe/Prague:20270107T170000", "DTEND;TZID=Europe/Prague:20270107T180000",
					"SUMMARY:Kroužek", "RRULE:FREQ=WEEKLY;COUNT=3")
				dav.put("k.ics", vcal(master))
				h, _ = davHub(t, dav)
				move = func() {
					dav.put("k.ics", vcal(master, block("UID:k@x", "RECURRENCE-ID;TZID=Europe/Prague:20270114T170000",
						"DTSTART;TZID=Europe/Prague:20270115T170000", "DTEND;TZID=Europe/Prague:20270115T180000", "SUMMARY:Kroužek")))
				}
			}
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			series := h.find("Kroužek")
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": series.ID, "version": series.Version, "scope": "all",
				"people": []string{"bara"}, "pickup": "adam", "remind_before": []int{30}, "prepare": true})
			h.sync()
			move()
			h.sync()
			items := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-15", "days": 1, "calendar": h.cal}).Items
			if len(items) != 1 {
				t.Fatalf("moved: %+v", items)
			}
			moved := famtest.Do[calendar.Event](h.World, "adam", "event_get", famtest.Args{"id": items[0].ID})
			if moved.ID == series.ID || len(moved.People) != 1 || moved.Pickup == "" || !slices.Equal(moved.RemindBefore, []int{30}) || !moved.Prepare {
				t.Errorf("people %v, pickup %q, remind %v, prepare %v", moved.People, moved.Pickup, moved.RemindBefore, moved.Prepare)
			}
			var told []string
			h.Must(h.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(principal_id::text||' '||to_char(at AT TIME ZONE 'UTC','MM-DD HH24:MI') ORDER BY 1),'{}')
				FROM notices WHERE object_id=$1 AND kind='event' AND state='planned'`, moved.ID).Scan(&told))
			want := []string{h.IDs["adam"].Principal.ID + " 01-15 15:30", h.IDs["bara"].Principal.ID + " 01-15 15:30"}
			slices.Sort(want)
			if !slices.Equal(told, want) {
				t.Errorf("reminders %v, want %v", told, want)
			}
		})
	}
}

// Z4: two sides that say the same again close their conflict, whichever of them
// came to it, and later changes are written again.
func TestAgreementClosesTheConflict(t *testing.T) {
	for _, who := range []string{"over there", "here"} {
		t.Run(who, func(t *testing.T) {
			dav := newDAV()
			event := func(title string) { dav.put("a.ics", single2027("a@x", title, "20270110")) }
			event("Akce A")
			server := httptest.NewServer(dav)
			defer server.Close()
			h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			h.rename("Akce A", "Akce B")
			event("Akce C")
			h.sync()
			if h.status().Conflicts != 1 {
				t.Fatalf("%+v", h.status())
			}
			title := "Akce B"
			if who == "here" {
				h.rename("Akce B", "Akce C")
				title = "Akce C"
			} else {
				event("Akce B")
			}
			h.sync()
			if h.status().Conflicts != 0 {
				t.Fatalf("still open: %+v", h.status())
			}
			h.rename(title, "Akce D")
			h.sync()
			h.sync()
			if got := dav.get("a.ics"); !strings.Contains(got, "SUMMARY:Akce D") || h.status().Conflicts != 0 {
				t.Errorf("not written:\n%s", got)
			}
		})
	}
}
