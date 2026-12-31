package recur

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func zone(t testing.TB, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func day(t testing.TB, s string) Date {
	t.Helper()
	d, err := ParseDate(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func keys(occ []Occurrence) []string {
	out := make([]string, len(occ))
	for i, o := range occ {
		out[i] = o.Key
	}
	return out
}

var (
	farPast   = time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	farFuture = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
)

func first(t testing.TB, s Series, n int) []string {
	t.Helper()
	occ, err := s.Between(farPast, farFuture, n)
	if err != nil {
		t.Fatal(err)
	}
	return keys(occ)
}

func expect(t testing.TB, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func allDay(t testing.TB, start string, r Rule) Series {
	t.Helper()
	return Series{Start: day(t, start), TZ: "Europe/Prague", Rule: &r}
}

func TestDate(t *testing.T) {
	d := day(t, "2026-02-28")
	if d.String() != "2026-02-28" || d.AddDays(1).String() != "2026-03-01" || d.Weekday() != time.Saturday {
		t.Fatalf("basic: %v %v %v", d, d.AddDays(1), d.Weekday())
	}
	if !d.Before(d.AddDays(1)) || !d.AddDays(1).After(d) || d.Compare(d) != 0 {
		t.Fatal("compare")
	}
	for _, bad := range []string{"", "2026-02-29", "2026-13-01", "2026-4-1", "x"} {
		if _, err := ParseDate(bad); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("ParseDate(%q) = %v", bad, err)
		}
	}
	b, err := json.Marshal(struct{ D Date }{d})
	if err != nil || string(b) != `{"D":"2026-02-28"}` {
		t.Fatalf("json %s %v", b, err)
	}
	var back struct{ D Date }
	if err := json.Unmarshal(b, &back); err != nil || back.D != d {
		t.Fatalf("unmarshal %v %v", back, err)
	}
	if !(Date{}).IsZero() || d.IsZero() {
		t.Fatal("IsZero")
	}
	late := time.Date(2026, 3, 31, 23, 0, 0, 0, time.UTC)
	if DateOf(late, zone(t, "Europe/Prague")).String() != "2026-04-01" {
		t.Fatal("DateOf")
	}
	if got := day(t, "2026-04-01").In(zone(t, "Europe/Prague")).UTC().Format(time.RFC3339); got != "2026-03-31T22:00:00Z" {
		t.Fatal(got)
	}
}

func TestLocalTimeAcrossDST(t *testing.T) {
	prague := zone(t, "Europe/Prague")
	for _, c := range []struct{ date, hhmm, utc string }{
		{"2026-03-29", "01:59", "2026-03-29T00:59:00Z"},
		{"2026-03-29", "02:00", "2026-03-29T01:00:00Z"}, // gap: becomes 03:00
		{"2026-03-29", "02:30", "2026-03-29T01:30:00Z"}, // gap: becomes 03:30
		{"2026-03-29", "03:00", "2026-03-29T01:00:00Z"},
		{"2026-10-25", "02:00", "2026-10-25T00:00:00Z"}, // ambiguous: first
		{"2026-10-25", "02:30", "2026-10-25T00:30:00Z"},
		{"2026-10-25", "03:00", "2026-10-25T02:00:00Z"},
		{"2027-03-28", "02:30", "2027-03-28T01:30:00Z"},
		{"2027-10-31", "02:30", "2027-10-31T00:30:00Z"},
	} {
		got, err := LocalTime(day(t, c.date), c.hhmm, prague)
		if err != nil || got.UTC().Format(time.RFC3339) != c.utc {
			t.Errorf("%s %s: %v %v, want %s", c.date, c.hhmm, got.UTC(), err, c.utc)
		}
	}
	for _, bad := range []string{"", "24:00", "2:00", "12:60", "12:00:00"} {
		if _, err := LocalTime(day(t, "2026-01-01"), bad, prague); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestDailyAcrossDSTKeepsKeyAndWallTime(t *testing.T) {
	for _, c := range []struct {
		start string
		utc   []string
	}{
		{"2026-03-28", []string{"2026-03-28T01:30", "2026-03-29T01:30", "2026-03-30T00:30"}},
		{"2026-10-24", []string{"2026-10-24T00:30", "2026-10-25T00:30", "2026-10-26T01:30"}},
		{"2027-03-27", []string{"2027-03-27T01:30", "2027-03-28T01:30", "2027-03-29T00:30"}},
		{"2027-10-30", []string{"2027-10-30T00:30", "2027-10-31T00:30", "2027-11-01T01:30"}},
	} {
		s := allDay(t, c.start, Rule{Freq: "daily", Count: 3})
		s.Time = "02:30"
		occ, err := s.Between(farPast, farFuture, 10)
		if err != nil || len(occ) != 3 {
			t.Fatal(occ, err)
		}
		for i, o := range occ {
			wantKey := day(t, c.start).AddDays(i).String() + "T02:30"
			if o.Key != wantKey || o.At.Format("2006-01-02T15:04") != c.utc[i] || o.At.Location() != time.UTC || o.AllDay {
				t.Errorf("%s[%d]: %s %v", c.start, i, o.Key, o.At)
			}
		}
	}
}

func TestAllDayOccurrence(t *testing.T) {
	s := allDay(t, "2026-03-29", Rule{Freq: "daily", Count: 2})
	occ, err := s.Between(farPast, farFuture, 10)
	if err != nil {
		t.Fatal(err)
	}
	if occ[0].Key != "2026-03-29" || !occ[0].AllDay || occ[0].At.Format(time.RFC3339) != "2026-03-28T23:00:00Z" || occ[1].At.Format(time.RFC3339) != "2026-03-29T22:00:00Z" {
		t.Fatal(occ)
	}
}

func TestHouseholdRules(t *testing.T) {
	// Tyre change on fixed days; the start itself is not one of them.
	tyres := allDay(t, "2026-02-10", Rule{Freq: "yearly", YearDates: []string{"11-01", "04-01"}})
	expect(t, first(t, tyres, 3), "2026-04-01", "2026-11-01", "2027-04-01")

	// 2026 has ISO week 53, so two odd weeks follow each other.
	odd := allDay(t, "2026-12-15", Rule{Freq: "weekly", Weekdays: []string{"tu"}, WeekParity: "odd"})
	expect(t, first(t, odd, 4), "2026-12-15", "2026-12-29", "2027-01-05", "2027-01-19")
	even := allDay(t, "2026-12-15", Rule{Freq: "weekly", Weekdays: []string{"tu"}, WeekParity: "even"})
	expect(t, first(t, even, 3), "2026-12-22", "2027-01-12", "2027-01-26")

	leap := allDay(t, "2028-02-29", Rule{Freq: "yearly"})
	expect(t, first(t, leap, 3), "2028-02-29", "2032-02-29", "2036-02-29")
	leapDate := allDay(t, "2026-01-01", Rule{Freq: "yearly", YearDates: []string{"02-29"}, Count: 2})
	expect(t, first(t, leapDate, 9), "2028-02-29", "2032-02-29")

	monthEnd := allDay(t, "2026-01-31", Rule{Freq: "monthly"})
	expect(t, first(t, monthEnd, 3), "2026-01-31", "2026-03-31", "2026-05-31")
	last := allDay(t, "2026-01-31", Rule{Freq: "monthly", MonthDays: []int{-1}})
	expect(t, first(t, last, 3), "2026-01-31", "2026-02-28", "2026-03-31")

	workday := allDay(t, "2026-01-01", Rule{Freq: "monthly", Weekdays: []string{"mo", "tu", "we", "th", "fr"}, SetPos: []int{-1}})
	expect(t, first(t, workday, 3), "2026-01-30", "2026-02-27", "2026-03-31")

	// Our own rules do not count a start that does not match.
	s := allDay(t, "2026-01-01", Rule{Freq: "weekly", Weekdays: []string{"mo"}, Count: 2})
	expect(t, first(t, s, 9), "2026-01-05", "2026-01-12")
	s.StartCounts = true
	expect(t, first(t, s, 9), "2026-01-01", "2026-01-05")
}

func TestImpossibleRuleEnds(t *testing.T) {
	for _, r := range []Rule{
		{Freq: "yearly", Months: []int{2}, MonthDays: []int{30}},
		{Freq: "monthly", Months: []int{2}, MonthDays: []int{30}, Count: 1},
		{Freq: "daily", Months: []int{2}, MonthDays: []int{30}},
		{Freq: "daily", Interval: 7, Weekdays: []string{"tu"}}, // every 7th day from a Monday
		{Freq: "weekly", Months: []int{4}, Weekdays: []string{"mo"}, SetPos: []int{2}},
		{Freq: "yearly", Interval: 10000, Months: []int{2}, MonthDays: []int{30}},
	} {
		s := allDay(t, "2026-01-05", r)
		began := time.Now()
		_, ok, err := s.Next(farPast)
		if ok || err != nil {
			t.Errorf("%+v: ok=%v err=%v", r, ok, err)
		}
		if d := time.Since(began); d > 2*time.Second {
			t.Errorf("%+v took %v", r, d)
		}
	}
}

func TestSingleAndExceptions(t *testing.T) {
	s := Series{Start: day(t, "2026-05-01"), Time: "18:00", TZ: "Europe/Prague"}
	expect(t, first(t, s, 9), "2026-05-01T18:00")
	s.RDates = []string{"2026-05-03T09:00", "2026-04-20T09:00", "2026-05-01T18:00"}
	expect(t, first(t, s, 9), "2026-04-20T09:00", "2026-05-01T18:00", "2026-05-03T09:00")
	s.ExDates = []string{"2026-05-01T18:00"}
	expect(t, first(t, s, 9), "2026-04-20T09:00", "2026-05-03T09:00")

	// EXDATE does not extend COUNT.
	c := allDay(t, "2026-05-01", Rule{Freq: "daily", Count: 3})
	c.ExDates = []string{"2026-05-02"}
	expect(t, first(t, c, 9), "2026-05-01", "2026-05-03")
}

func TestWindowAndNext(t *testing.T) {
	s := allDay(t, "2000-01-01", Rule{Freq: "daily"})
	s.Time = "12:00"
	from := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC) // exactly 12:00 in Prague
	occ, err := s.Between(from, from.Add(48*time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, keys(occ), "2026-06-01T12:00", "2026-06-02T12:00") // half open
	n, ok, err := s.Next(from)
	if err != nil || !ok || n.Key != "2026-06-02T12:00" {
		t.Fatal(n, ok, err)
	}
	n, ok, err = s.NextAfterKey("2026-06-02T12:00")
	if err != nil || !ok || n.Key != "2026-06-03T12:00" {
		t.Fatal(n, ok, err)
	}
	if occ, _ := s.Between(from, from.AddDate(50, 0, 0), 0); len(occ) != maxOccurrences {
		t.Fatal("unbounded", len(occ))
	}
	done := allDay(t, "2026-01-01", Rule{Freq: "daily", Count: 1})
	if _, ok, err := done.NextAfterKey("2026-01-01"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, _, err := done.NextAfterKey("2026-01-01T10:00"); err == nil {
		t.Fatal("timed key on all-day series")
	}
}

func TestInvalidSeries(t *testing.T) {
	ok := Series{Start: day(t, "2026-01-01"), TZ: "Europe/Prague"}
	for name, mutate := range map[string]func(*Series){
		"no start":   func(s *Series) { s.Start = Date{} },
		"no zone":    func(s *Series) { s.TZ = "" },
		"local zone": func(s *Series) { s.TZ = "Local" },
		"bad zone":   func(s *Series) { s.TZ = "Mars/Base" },
		"bad time":   func(s *Series) { s.Time = "25:00" },
		"bad rule":   func(s *Series) { s.Rule = &Rule{Freq: "hourly"} },
		"bad exdate": func(s *Series) { s.ExDates = []string{"nope"} },
		"bad rdate":  func(s *Series) { s.RDates = []string{"2026-01-01T10:00"} },
	} {
		s := ok
		mutate(&s)
		if _, err := s.Between(farPast, farFuture, 5); !errors.Is(err, domain.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSplit(t *testing.T) {
	split := func(s Series, key string) {
		t.Helper()
		whole := first(t, s, 40)
		before, after, err := s.SplitAt(key)
		if err != nil {
			t.Fatal(key, err)
		}
		b, a := first(t, before, 40), first(t, after, 40)
		at := slices.Index(whole, key)
		expect(t, b, whole[:at]...)
		// An endless series fills the window again after the split.
		n := min(len(a), len(whole)-at)
		if len(whole) < 40 && len(a) != n {
			t.Errorf("%s: after has %v", key, a)
		}
		expect(t, a[:n], whole[at:at+n]...)
	}

	counted := allDay(t, "2026-01-05", Rule{Freq: "weekly", Interval: 2, Weekdays: []string{"mo", "fr"}, Count: 9})
	counted.ExDates = []string{"2026-01-09", "2026-02-06"}
	counted.RDates = []string{"2026-01-07", "2026-02-10"}
	for _, key := range first(t, counted, 40) {
		split(counted, key)
	}
	before, after, err := counted.SplitAt("2026-01-19")
	if err != nil || before.Rule.Count != 2 || after.Rule.Count != 7 || counted.Rule.Count != 9 {
		t.Fatal(before.Rule, after.Rule, err)
	}
	expect(t, before.ExDates, "2026-01-09")
	expect(t, after.ExDates, "2026-02-06")
	expect(t, before.RDates, "2026-01-07")
	expect(t, after.RDates, "2026-02-10")

	endless := allDay(t, "2026-01-31", Rule{Freq: "monthly"})
	endless.Time = "08:00"
	for _, key := range first(t, endless, 6) {
		split(endless, key)
	}

	// Extra dates after the rule has run out, and a series without a rule.
	short := allDay(t, "2026-01-01", Rule{Freq: "daily", Count: 2})
	short.RDates = []string{"2026-03-01", "2026-04-01"}
	for _, key := range first(t, short, 9) {
		split(short, key)
	}
	single := Series{Start: day(t, "2026-01-01"), TZ: "UTC", RDates: []string{"2026-02-01", "2026-03-01"}}
	for _, key := range first(t, single, 9) {
		split(single, key)
	}

	// A foreign series whose start does not match its rule.
	foreign := allDay(t, "2026-01-01", Rule{Freq: "weekly", Weekdays: []string{"mo"}, Count: 4})
	foreign.StartCounts = true
	for _, key := range first(t, foreign, 9) {
		split(foreign, key)
	}

	if _, _, err := counted.SplitAt("2026-01-06"); !errors.Is(err, domain.ErrInvalid) {
		t.Fatal(err)
	}
}
