package calsync

// Findings of the second whole-project review.

import (
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

// reminded says when whom the event still tells.
func (h hub) reminded(id string) []string {
	h.T.Helper()
	var told []string
	h.Must(h.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(principal_id::text||' '||to_char(at AT TIME ZONE 'UTC','MM-DD HH24:MI') ORDER BY 1),'{}')
		FROM notices WHERE object_id=$1 AND kind='event' AND state='planned'`, id).Scan(&told))
	return told
}

// Z25: an event whose address changes stays the same event, with what the Hub
// keeps for it, whether both halves come at once or one after the other.
func TestEventAtANewAddress(t *testing.T) {
	for _, side := range []string{"caldav", "google"} {
		for _, order := range []string{"together", "new first", "old first"} {
			t.Run(side+" "+order, func(t *testing.T) {
				var h hub
				var appear, vanish func()
				if side == "google" {
					g := newGoogle()
					at := func(v string) *gTime { return &gTime{DateTime: v, TimeZone: "Europe/Prague"} }
					event := gEvent{ID: "a", ICalUID: "k@x", Summary: "Kroužek", Start: at("2027-01-07T17:00:00+01:00"), End: at("2027-01-07T18:00:00+01:00")}
					g.set(event)
					h, _ = googleHub(t, g)
					appear = func() { n := event; n.ID = "b"; g.set(n) }
					vanish = func() { g.set(gEvent{ID: "a", ICalUID: "k@x", Status: "cancelled"}) }
				} else {
					dav := newDAV()
					data := vcal(block("UID:k@x", "DTSTART;TZID=Europe/Prague:20270107T170000", "DTEND;TZID=Europe/Prague:20270107T180000", "SUMMARY:Kroužek"))
					dav.put("a.ics", data)
					h, _ = davHub(t, dav)
					appear = func() { dav.put("b.ics", data) }
					vanish = func() { dav.remove("a.ics") }
				}
				h.sync()
				h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
				ev := h.find("Kroužek")
				famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
					"people": []string{"bara"}, "remind_before": []int{30}})
				h.sync()
				want := h.reminded(ev.ID)
				switch order {
				case "together":
					appear()
					vanish()
					h.sync()
				case "new first":
					appear()
					h.sync()
					vanish()
					h.sync()
				case "old first":
					vanish()
					h.sync()
					appear()
					h.sync()
				}
				h.sync()
				got := h.find("Kroužek")
				after := famtest.Do[calendar.Event](h.World, "adam", "event_get", famtest.Args{"id": got.ID})
				if got.ID != ev.ID || after.Status != calendar.Active || len(after.People) != 1 || !slices.Equal(after.RemindBefore, []int{30}) {
					t.Errorf("was %s, is %s %s people %v remind %v", ev.ID, got.ID, after.Status, after.People, after.RemindBefore)
				}
				if told := h.reminded(ev.ID); !slices.Equal(told, want) || len(want) == 0 {
					t.Errorf("reminders %v, want %v", told, want)
				}
				if h.status().Conflicts != 0 {
					t.Errorf("%+v", h.status())
				}
			})
		}
	}
}

// Z26: whatever the two sides did to an open conflict, it is either still a
// difference for a person to decide or it is closed and both sides agree.
// A is what was agreed, B the Hub's change, C the other side's, D a later one.
func TestConflictThroughItsStates(t *testing.T) {
	for _, row := range []struct {
		hub, there string // what each side comes to after the conflict B/C; "-" deleted
		open       bool
		both       string // where the two agree; "-" nowhere left
	}{
		{"A", "D", false, "D"},
		{"A", "C", true, ""}, // nothing new comes: still for a person
		{"A", "A", false, "A"},
		{"A", "B", false, "B"},
		{"B", "A", false, "B"},
		{"B", "B", false, "B"},
		{"B", "D", true, ""},
		{"C", "C", false, "C"},
		{"D", "D", false, "D"},
		{"A", "-", false, "-"},
		{"B", "-", true, ""},
		{"-", "A", false, "-"},
		{"-", "D", true, ""},
		{"-", "-", false, "-"},
	} {
		t.Run(row.hub+"/"+row.there, func(t *testing.T) {
			dav := newDAV()
			event := func(v string) { dav.put("a.ics", single2027("a@x", "Akce "+v, "20270110")) }
			event("A")
			server := httptest.NewServer(dav)
			defer server.Close()
			h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			h.rename("Akce A", "Akce B")
			event("C")
			h.sync()
			if h.status().Conflicts != 1 {
				t.Fatalf("%+v", h.status())
			}
			switch row.hub {
			case "B":
			case "-":
				ev := h.find("Akce B")
				famtest.Do[calendar.Saved](h.World, "adam", "event_cancel", famtest.Args{"id": ev.ID, "version": ev.Version})
			default:
				h.rename("Akce B", "Akce "+row.hub)
			}
			switch row.there {
			case "C":
			case "-":
				dav.remove("a.ics")
			default:
				event(row.there)
			}
			h.sync()
			h.sync()
			if open := h.status().Conflicts != 0; open != row.open {
				t.Fatalf("open %v: %+v\n%s", open, h.status(), dav.get("a.ics"))
			}
			if row.open {
				// Both versions a person is shown are what each side says now.
				says := func(side string) Version {
					if side == "-" {
						return Version{Deleted: true}
					}
					return Version{Title: "Akce " + side}
				}
				list, err := h.s.Conflicts(ctx, h.IDs["adam"])
				h.Must(err)
				for _, x := range []struct{ got, want Version }{{list[0].Hub, says(row.hub)}, {list[0].Remote, says(row.there)}} {
					if x.got.Deleted != x.want.Deleted || !x.want.Deleted && x.got.Title != x.want.Title {
						t.Errorf("shown %+v, want %+v", x.got, x.want)
					}
				}
				return
			}
			here := h.events("2027-01-10", 1)
			there := strings.Join(dav.all(), "")
			if row.both == "-" {
				if len(here) != 0 && !strings.Contains(strings.Join(here, ""), "cancelled") || strings.Contains(there, "SUMMARY") {
					t.Errorf("here %v, there %s", here, there)
				}
				return
			}
			if !strings.Contains(strings.Join(here, ""), "Akce "+row.both) || !strings.Contains(there, "SUMMARY:Akce "+row.both) {
				t.Errorf("here %v, there %s", here, there)
			}
		})
	}
}

// Z33: events already sent do not fill the choice of what to send.
func TestSentEventsDoNotStarveTheNewOnes(t *testing.T) {
	defer func(n int) { calendar.CandidateLimit = n }(calendar.CandidateLimit)
	calendar.CandidateLimit = 1
	dav := newDAV()
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	for _, title := range []string{"První", "Druhá", "Třetí"} {
		famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": title, "start": "2027-01-10T10:00", "calendar": h.cal})
		h.Advance(time.Minute)
		h.sync()
	}
	if got := strings.Join(dav.all(), ""); !strings.Contains(got, "SUMMARY:Třetí") {
		t.Errorf("not sent:\n%s", got)
	}
}
