package calsync

// Faults found by the eighth review: the exact times of occurrences.

import (
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/calendar/ical"
	"familyhub/internal/famtest"
)

// instants of the values of one property, to the second.
func instants(t *testing.T, p ical.Prop) (out []time.Time) {
	t.Helper()
	for v := range strings.SplitSeq(p.Value, ",") {
		m, err := reading{household: famtest.Prague}.time(p, v)
		if err != nil || len(v) < len(icsTime) {
			t.Fatalf("%s: %q %v", p.Name, v, err)
		}
		sec, _ := time.ParseDuration(v[len(icsTime)-2:len(icsTime)] + "s")
		out = append(out, m.at.Add(sec))
	}
	return out
}

// there is what the other side holds: the start of the series, its cancelled
// moments and its changed occurrences as name, start and end.
type there struct {
	series time.Time
	exdate []time.Time
	parts  [][3]time.Time
}

func (s there) String() string {
	f := func(t time.Time) string { return t.UTC().Format("01-02T15:04:05Z") }
	out := "series " + f(s.series) + " exdate"
	for _, t := range s.exdate {
		out += " " + f(t)
	}
	for _, p := range s.parts {
		out += " part " + f(p[0]) + " " + f(p[1]) + "-" + f(p[2])
	}
	return out
}

func davThere(t *testing.T, text string) (out there) {
	t.Helper()
	root, err := ical.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range root.Children {
		if c.Name != "VEVENT" {
			continue
		}
		one := func(name string) time.Time {
			p, ok := c.Get(name)
			if !ok {
				t.Fatalf("no %s:\n%s", name, text)
			}
			return instants(t, p)[0]
		}
		if _, ok := c.Get("RECURRENCE-ID"); ok {
			out.parts = append(out.parts, [3]time.Time{one("RECURRENCE-ID"), one("DTSTART"), one("DTEND")})
			continue
		}
		out.series = one("DTSTART")
		for _, p := range c.Props {
			if p.Name == "EXDATE" {
				out.exdate = append(out.exdate, instants(t, p)...)
			}
		}
	}
	return out
}

func googleThere(t *testing.T, g *fakeGoogle) (out there) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	at := func(v string) time.Time {
		out, err := time.Parse(time.RFC3339, v)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	master := g.events["lekce"]
	out.series = at(master.Start.DateTime)
	for _, line := range master.Recurrence {
		if !strings.HasPrefix(line, "EXDATE") {
			continue
		}
		root, err := ical.Parse([]byte("BEGIN:VCALENDAR\n" + line + "\nEND:VCALENDAR\n"))
		if err != nil {
			t.Fatal(err)
		}
		out.exdate = append(out.exdate, instants(t, root.Props[0])...)
	}
	for id, e := range g.events {
		if e.SeriesID != "lekce" {
			continue
		}
		_, name, _ := strings.Cut(id, "_")
		named, err := time.Parse("20060102T150405Z", name)
		if err != nil {
			t.Fatal(err)
		}
		out.parts = append(out.parts, [3]time.Time{named, at(e.Start.DateTime), at(e.End.DateTime)})
	}
	return out
}

// J1, J2: every moment the Hub writes is the one that holds on the other side:
// an added date has that of its RDATE, any other occurrence that of the start of
// its series, and the length is added to the instant. All cases change the
// occurrence of the night the clocks go back.
func TestExactMomentsOfOccurrences(t *testing.T) {
	utc := func(s string) time.Time {
		at, err := time.Parse("01-02T15:04:05", s)
		if err != nil {
			t.Fatal(err)
		}
		return at.AddDate(2027, 0, 0)
	}
	// Each series lasts 1:59:30 and starts at 01:00:30; an added date is at
	// 01:00:00.
	type series struct {
		start, rdate, rrule string
		first               time.Time // the start of the series
		due                 time.Time // the occurrence of 31 October
	}
	kinds := map[string]series{
		"usual": {"20271024T010030", "20271027T010000", "FREQ=WEEKLY;COUNT=3", utc("10-23T23:00:30"), utc("10-30T23:00:30")},
		"added": {"20271017T010030", "20271031T010000", "FREQ=WEEKLY;COUNT=2", utc("10-16T23:00:30"), utc("10-30T23:00:00")},
	}
	const length = time.Hour + 59*time.Minute + 30*time.Second
	for _, side := range []string{"caldav dtend", "caldav duration", "google"} {
		for kind, s := range kinds {
			for _, op := range []string{"cancel", "rename", "length of one", "cancel, then length", "rename, then length"} {
				t.Run(side+"/"+kind+"/"+op, func(t *testing.T) {
					prague := func(v string) time.Time {
						at, err := time.ParseInLocation(icsTime, v, famtest.Prague)
						if err != nil {
							t.Fatal(err)
						}
						return at
					}
					end := prague(s.start).Add(length)
					var h hub
					var read func() there
					if side == "google" {
						g := newGoogle()
						g.set(gEvent{ID: "lekce", Summary: "Lekce",
							Start:      &gTime{DateTime: prague(s.start).Format(time.RFC3339), TimeZone: "Europe/Prague"},
							End:        &gTime{DateTime: end.Format(time.RFC3339), TimeZone: "Europe/Prague"},
							Recurrence: []string{"RRULE:" + s.rrule, "RDATE;TZID=Europe/Prague:" + s.rdate}})
						h, _ = googleHub(t, g)
						read = func() there { return googleThere(t, g) }
					} else {
						dav := newDAV()
						long := "DURATION:PT1H59M30S"
						if side == "caldav dtend" {
							long = "DTEND;TZID=Europe/Prague:" + end.Format(icsTime)
						}
						dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:"+s.start, long, "SUMMARY:Lekce",
							"RRULE:"+s.rrule, "RDATE;TZID=Europe/Prague:"+s.rdate)))
						h, _ = davHub(t, dav)
						read = func() there { return davThere(t, dav.get("a.ics")) }
					}
					h.sync()
					h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
					list := func() []calendar.Event {
						return famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-10-17", "days": 28}).Items
					}
					target := func() (calendar.Event, bool) {
						l := list()
						i := slices.IndexFunc(l, func(e calendar.Event) bool { return strings.HasPrefix(e.Occurrence, "2027-10-31") })
						if i < 0 {
							return calendar.Event{}, false
						}
						return l[i], true
					}
					change := func(cmd string, args famtest.Args) {
						ev, ok := target()
						if !ok {
							t.Fatalf("no occurrence: %+v", list())
						}
						args["id"], args["version"] = ev.ID, ev.Version
						if args["scope"] != "all" {
							args["scope"], args["occurrence"] = "this", ev.Occurrence
						}
						famtest.Do[any](h.World, "adam", cmd, args)
						h.sync()
					}
					shorter := func() {
						ev := list()[0]
						from := prague(s.start).Truncate(time.Minute)
						famtest.Do[any](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "scope": "all",
							"start": from.Format(keyTime), "end": from.Add(90 * time.Minute).Format(keyTime)})
						h.sync()
					}
					count := len(list())
					want := there{series: s.first}
					switch op {
					case "cancel":
						change("event_cancel", famtest.Args{})
						want.exdate = []time.Time{s.due}
					case "rename":
						change("event_update", famtest.Args{"title": "Jinak"})
						want.parts = [][3]time.Time{{s.due, s.due, s.due.Add(length)}}
					case "length of one":
						change("event_update", famtest.Args{"end": "2027-10-31T04:00"})
						want.parts = [][3]time.Time{{s.due, s.due, s.due.Truncate(time.Minute).Add(4 * time.Hour).Add(time.Duration(s.due.Second()) * time.Second)}}
					case "cancel, then length":
						change("event_cancel", famtest.Args{})
						shorter()
						want.exdate = []time.Time{s.due}
					case "rename, then length":
						change("event_update", famtest.Args{"title": "Jinak"})
						shorter()
						// A changed occurrence keeps the times it had.
						want.parts = [][3]time.Time{{s.due, s.due, s.due.Add(length)}}
					}
					h.sync()
					if got := read(); got.String() != want.String() {
						t.Errorf("there:\n%s\nwant:\n%s", got, want)
					}
					if want.exdate != nil {
						count--
						if ev, ok := target(); ok {
							t.Errorf("shown again: %+v", ev)
						}
					}
					if n := len(list()); n != count || h.status().Conflicts != 0 {
						t.Errorf("%d occurrences, want %d, %d conflicts", n, count, h.status().Conflicts)
					}
				})
			}
		}
	}
}

// K3: the rule of a series counts from its local start, also one the clocks
// skip: a change of its length moves no later occurrence.
func TestLengthOfASeriesFromTheSkippedHour(t *testing.T) {
	for _, side := range []string{"caldav", "google"} {
		t.Run(side, func(t *testing.T) {
			var h hub
			var start func() string
			if side == "google" {
				g := newGoogle()
				// Google answers with the offset that holds: the hour it skips reads as 03:30.
				g.set(gEvent{ID: "lekce", Summary: "Lekce", Start: &gTime{DateTime: "2027-03-28T03:30:30+02:00", TimeZone: "Europe/Prague"},
					End: &gTime{DateTime: "2027-03-28T04:30:30+02:00", TimeZone: "Europe/Prague"}, Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=3"}})
				h, _ = googleHub(t, g)
				start = func() string {
					g.mu.Lock()
					defer g.mu.Unlock()
					return g.events["lekce"].Start.DateTime
				}
			} else {
				dav := newDAV()
				dav.put("a.ics", vcal(block("UID:a@x", "DTSTART;TZID=Europe/Prague:20270328T023030", "DTEND;TZID=Europe/Prague:20270328T043030",
					"SUMMARY:Lekce", "RRULE:FREQ=DAILY;COUNT=3")))
				h, _ = davHub(t, dav)
				start = func() string { return lines(dav.get("a.ics")) }
			}
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			list := func() []calendar.Event {
				return famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-03-28", "days": 3}).Items
			}
			before := list()
			first := before[0]
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": first.ID, "version": first.Version, "scope": "all",
				"end": "2027-03-28T05:00"})
			h.sync()
			h.sync()
			want := "DTSTART;TZID=Europe/Prague:20270328T023030"
			if side == "google" {
				want = "2027-03-28T03:30:30+02:00"
			}
			if got := start(); !strings.Contains(got, want) {
				t.Errorf("start written as:\n%s\nwant %s", got, want)
			}
			after := list()
			if len(after) != 3 || after[1].Start != before[1].Start || after[2].Start != before[2].Start || h.status().Conflicts != 0 {
				t.Errorf("before %+v\nafter %+v", before, after)
			}
		})
	}
}

// K5: UTC is written with a Z, never as a zone of that name (the simulator
// refuses a zone without a definition).
func TestSeriesInUTCIsWrittenWithZ(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", vcal(block("UID:a@x", "DTSTART:20270322T170030Z", "DTEND:20270322T180030Z", "SUMMARY:Lekce",
		"RRULE:FREQ=WEEKLY;COUNT=3", "RDATE:20270325T170000Z")))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	// 22nd, 25th (added), 29th, 5th
	h.retitle(1, "Navíc")
	h.drop(2)
	famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Hovor", "start": "2027-04-01T09:00", "time_zone": "UTC",
		"repeat": famtest.Args{"freq": "weekly", "count": 3}, "calendar": h.cal})
	h.sync()
	got := lines(dav.get("a.ics"))
	for _, want := range []string{"DTSTART:20270322T170030Z", "DTEND:20270322T180030Z", "RDATE:20270325T170000Z",
		"RECURRENCE-ID:20270325T170000Z", "DTEND:20270325T180000Z", "EXDATE:20270329T170030Z"} {
		if !strings.Contains(got, want) {
			t.Errorf("written without %s:\n%s", want, got)
		}
	}
	var made string
	for _, text := range dav.all() {
		if strings.Contains(text, "SUMMARY:Hovor") {
			made = text
		}
	}
	if !strings.Contains(made, "DTSTART:20270401T090000Z") || h.status().Conflicts != 0 {
		t.Errorf("created:\n%s\n%+v", made, h.status())
	}
}
