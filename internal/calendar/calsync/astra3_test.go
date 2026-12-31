package calsync

// Findings of the third whole-project review.

import (
	"slices"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
)

func lesson3(uid, title, day string) string {
	return vcal(block("UID:"+uid, "DTSTART;TZID=Europe/Prague:"+day+"T170000", "DTEND;TZID=Europe/Prague:"+day+"T180000", "SUMMARY:"+title))
}

// here is each active event of January with who it concerns, as a person sees it.
func (h hub) people() []string {
	h.T.Helper()
	out := []string{}
	for _, ev := range famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-01", "days": 31, "calendar": h.cal}).Items {
		full := famtest.Do[calendar.Event](h.World, "adam", "event_get", famtest.Args{"id": ev.ID})
		if full.Status == calendar.Active {
			out = append(out, strings.TrimSpace(full.Title+" "+strings.Join(full.People, "+")))
		}
	}
	slices.Sort(out)
	return out
}

func (h hub) concerns(title, who string) {
	h.T.Helper()
	ev := h.find(title)
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "people": []string{who}})
}

// Z41: another event at a used address is another event: nothing the Hub kept
// for the old one passes to it, whatever else moves at the same time.
func TestAddressTakenByAnotherEvent(t *testing.T) {
	type world struct {
		dav *fakeDAV
		h   hub
	}
	setup := func(t *testing.T) world {
		dav := newDAV()
		dav.put("a.ics", lesson3("a@x", "Plavání", "20270107"))
		dav.put("b.ics", lesson3("b@x", "Housle", "20270108"))
		h, _ := davHub(t, dav)
		h.sync()
		h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
		h.concerns("Plavání", "bara")
		h.concerns("Housle", "adam")
		h.sync()
		return world{dav, h}
	}
	check := func(t *testing.T, h hub, want ...string) {
		t.Helper()
		if got := h.people(); !slices.Equal(got, want) {
			t.Errorf("here %q, want %q", got, want)
		}
	}
	t.Run("replaced", func(t *testing.T) {
		w := setup(t)
		w.dav.put("a.ics", lesson3("c@x", "Zubař", "20270120"))
		w.h.sync()
		w.h.sync()
		check(t, w.h, "Housle Adam", "Zubař")
	})
	t.Run("swapped", func(t *testing.T) {
		w := setup(t)
		w.dav.put("a.ics", lesson3("b@x", "Housle", "20270108"))
		w.dav.put("b.ics", lesson3("a@x", "Plavání", "20270107"))
		w.h.sync()
		check(t, w.h, "Housle Adam", "Plavání Bára")
		if w.h.status().Conflicts != 0 {
			t.Errorf("%+v", w.h.status())
		}
	})
	t.Run("moved away and taken", func(t *testing.T) {
		w := setup(t)
		w.dav.put("c.ics", lesson3("a@x", "Plavání", "20270107"))
		w.dav.put("a.ics", lesson3("c@x", "Zubař", "20270120"))
		w.h.sync()
		check(t, w.h, "Housle Adam", "Plavání Bára", "Zubař")
	})
	t.Run("taken, then found elsewhere", func(t *testing.T) {
		w := setup(t)
		w.dav.put("a.ics", lesson3("c@x", "Zubař", "20270120"))
		w.h.sync()
		check(t, w.h, "Housle Adam", "Zubař")
		w.dav.put("c.ics", lesson3("a@x", "Plavání", "20270107"))
		w.h.sync()
		check(t, w.h, "Housle Adam", "Plavání Bára", "Zubař")
	})
	for _, decide := range []bool{true, false} {
		name := "change not sent yet, the Hub's version kept"
		if !decide {
			name = "change not sent yet, removal taken"
		}
		t.Run(name, func(t *testing.T) {
			w := setup(t)
			w.h.rename("Plavání", "Plavání v bazénu")
			w.dav.put("a.ics", lesson3("c@x", "Zubař", "20270120"))
			w.h.sync()
			check(t, w.h, "Housle Adam", "Plavání v bazénu Bára", "Zubař")
			list, err := w.h.s.Conflicts(ctx, w.h.IDs["adam"])
			w.h.Must(err)
			if len(list) != 1 || list[0].Hub.Title != "Plavání v bazénu" || !list[0].Remote.Deleted {
				t.Fatalf("%+v", list)
			}
			w.h.Must(w.h.s.Resolve(ctx, w.h.IDs["adam"], list[0].ID, decide, list[0].Seen))
			w.h.sync()
			w.h.sync()
			want := []string{"Housle Adam", "Zubař"}
			if decide {
				want = []string{"Housle Adam", "Plavání v bazénu Bára", "Zubař"}
			}
			check(t, w.h, want...)
			there := strings.Join(w.dav.all(), "")
			if strings.Contains(there, "SUMMARY:Plavání v bazénu") != decide || !strings.Contains(there, "SUMMARY:Zubař") {
				t.Errorf("there:\n%s", there)
			}
		})
	}
	t.Run("google", func(t *testing.T) {
		g := newGoogle()
		at := func(v string) *gTime { return &gTime{DateTime: v, TimeZone: "Europe/Prague"} }
		g.set(gEvent{ID: "a", ICalUID: "a@x", Summary: "Plavání", Start: at("2027-01-07T17:00:00+01:00"), End: at("2027-01-07T18:00:00+01:00")})
		h, _ := googleHub(t, g)
		h.sync()
		h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
		h.concerns("Plavání", "bara")
		g.set(gEvent{ID: "a", ICalUID: "c@x", Summary: "Zubař", Start: at("2027-01-20T17:00:00+01:00"), End: at("2027-01-20T18:00:00+01:00")})
		h.sync()
		check(t, h, "Zubař")
	})
}
