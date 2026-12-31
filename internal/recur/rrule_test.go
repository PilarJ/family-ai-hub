package recur

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

// ds expands "1997: 9/2 4 6; 10/1; 1998: 1/5" into timed or all-day keys.
func ds(spec, suffix string) []string {
	var out []string
	year, month := 0, 0
	for _, f := range strings.Fields(strings.ReplaceAll(spec, ";", " ")) {
		if y, ok := strings.CutSuffix(f, ":"); ok {
			year, _ = strconv.Atoi(y)
			continue
		}
		if m, d, ok := strings.Cut(f, "/"); ok {
			month, _ = strconv.Atoi(m)
			f = d
		}
		from, to, isRange := strings.Cut(f, "-")
		a, _ := strconv.Atoi(from)
		b := a
		if isRange {
			b, _ = strconv.Atoi(to)
		}
		for d := a; d <= b; d++ {
			out = append(out, fmt.Sprintf("%04d-%02d-%02d%s", year, month, d, suffix))
		}
	}
	return out
}

// Examples of RFC 5545 section 3.8.5.3, DTSTART 09:00 America/New_York.
// finite means the RFC shows the whole set.
var rfcExamples = []struct {
	start, rule, want string
	finite            bool
}{
	{"1997-09-02", "FREQ=DAILY;COUNT=10", "1997: 9/2-11", true},
	{"1997-09-02", "FREQ=DAILY;UNTIL=19971224T000000Z", "1997: 9/2-30 10/1-31 11/1-30 12/1-23", true},
	{"1997-09-02", "FREQ=DAILY;INTERVAL=2", "1997: 9/2 4 6 8 10 12 14 16 18 20", false},
	{"1997-09-02", "FREQ=DAILY;INTERVAL=10;COUNT=5", "1997: 9/2 12 22 10/2 12", true},
	{"1998-01-01", "FREQ=YEARLY;UNTIL=20000131T140000Z;BYMONTH=1;BYDAY=SU,MO,TU,WE,TH,FR,SA", "1998: 1/1-31 1999: 1/1-31 2000: 1/1-31", true},
	{"1998-01-01", "FREQ=DAILY;UNTIL=20000131T140000Z;BYMONTH=1", "1998: 1/1-31 1999: 1/1-31 2000: 1/1-31", true},
	{"1997-09-02", "FREQ=WEEKLY;COUNT=10", "1997: 9/2 9 16 23 30 10/7 14 21 28 11/4", true},
	{"1997-09-02", "FREQ=WEEKLY;UNTIL=19971224T000000Z", "1997: 9/2 9 16 23 30 10/7 14 21 28 11/4 11 18 25 12/2 9 16 23", true},
	{"1997-09-02", "FREQ=WEEKLY;INTERVAL=2;WKST=SU", "1997: 9/2 16 30 10/14 28 11/11 25 12/9 23", false},
	{"1997-09-02", "FREQ=WEEKLY;UNTIL=19971007T000000Z;WKST=SU;BYDAY=TU,TH", "1997: 9/2 4 9 11 16 18 23 25 30 10/2", true},
	{"1997-09-02", "FREQ=WEEKLY;COUNT=10;WKST=SU;BYDAY=TU,TH", "1997: 9/2 4 9 11 16 18 23 25 30 10/2", true},
	{"1997-09-01", "FREQ=WEEKLY;INTERVAL=2;UNTIL=19971224T000000Z;WKST=SU;BYDAY=MO,WE,FR", "1997: 9/1 3 5 15 17 19 29 10/1 3 13 15 17 27 29 31 11/10 12 14 24 26 28 12/8 10 12 22", true},
	{"1997-09-02", "FREQ=WEEKLY;INTERVAL=2;COUNT=8;WKST=SU;BYDAY=TU,TH", "1997: 9/2 4 16 18 30 10/2 14 16", true},
	{"1997-09-05", "FREQ=MONTHLY;COUNT=10;BYDAY=1FR", "1997: 9/5 10/3 11/7 12/5 1998: 1/2 2/6 3/6 4/3 5/1 6/5", true},
	{"1997-09-05", "FREQ=MONTHLY;UNTIL=19971224T000000Z;BYDAY=1FR", "1997: 9/5 10/3 11/7 12/5", true},
	{"1997-09-07", "FREQ=MONTHLY;INTERVAL=2;COUNT=10;BYDAY=1SU,-1SU", "1997: 9/7 28 11/2 30 1998: 1/4 25 3/1 29 5/3 31", true},
	{"1997-09-22", "FREQ=MONTHLY;COUNT=6;BYDAY=-2MO", "1997: 9/22 10/20 11/17 12/22 1998: 1/19 2/16", true},
	{"1997-09-28", "FREQ=MONTHLY;BYMONTHDAY=-3", "1997: 9/28 10/29 11/28 12/29 1998: 1/29 2/26", false},
	{"1997-09-02", "FREQ=MONTHLY;COUNT=10;BYMONTHDAY=2,15", "1997: 9/2 15 10/2 15 11/2 15 12/2 15 1998: 1/2 15", true},
	{"1997-09-30", "FREQ=MONTHLY;COUNT=10;BYMONTHDAY=1,-1", "1997: 9/30 10/1 31 11/1 30 12/1 31 1998: 1/1 31 2/1", true},
	{"1997-09-10", "FREQ=MONTHLY;INTERVAL=18;COUNT=10;BYMONTHDAY=10,11,12,13,14,15", "1997: 9/10-15 1999: 3/10-13", true},
	{"1997-09-02", "FREQ=MONTHLY;INTERVAL=2;BYDAY=TU", "1997: 9/2 9 16 23 30 11/4 11 18 25 1998: 1/6 13 20 27 3/3 10 17 24 31", false},
	{"1997-06-10", "FREQ=YEARLY;COUNT=10;BYMONTH=6,7", "1997: 6/10 7/10 1998: 6/10 7/10 1999: 6/10 7/10 2000: 6/10 7/10 2001: 6/10 7/10", true},
	{"1997-03-10", "FREQ=YEARLY;INTERVAL=2;COUNT=10;BYMONTH=1,2,3", "1997: 3/10 1999: 1/10 2/10 3/10 2001: 1/10 2/10 3/10 2003: 1/10 2/10 3/10", true},
	{"1997-05-19", "FREQ=YEARLY;BYDAY=20MO", "1997: 5/19 1998: 5/18 1999: 5/17", false},
	{"1997-03-13", "FREQ=YEARLY;BYMONTH=3;BYDAY=TH", "1997: 3/13 20 27 1998: 3/5 12 19 26 1999: 3/4 11 18 25", false},
	{"1997-06-05", "FREQ=YEARLY;BYDAY=TH;BYMONTH=6,7,8", "1997: 6/5 12 19 26 7/3 10 17 24 31 8/7 14 21 28 1998: 6/4 11 18 25 7/2 9 16 23 30 8/6 13 20 27", false},
	{"1997-09-13", "FREQ=MONTHLY;BYDAY=SA;BYMONTHDAY=7,8,9,10,11,12,13", "1997: 9/13 10/11 11/8 12/13 1998: 1/10 2/7 3/7 4/11 5/9 6/13", false},
	{"1996-11-05", "FREQ=YEARLY;INTERVAL=4;BYMONTH=11;BYDAY=TU;BYMONTHDAY=2,3,4,5,6,7,8", "1996: 11/5 2000: 11/7 2004: 11/2", false},
	{"1997-09-04", "FREQ=MONTHLY;COUNT=3;BYDAY=TU,WE,TH;BYSETPOS=3", "1997: 9/4 10/7 11/6", true},
	{"1997-09-29", "FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-2", "1997: 9/29 10/30 11/27 12/30 1998: 1/29 2/26 3/30", false},
	{"1997-08-05", "FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=TU,SU;WKST=MO", "1997: 8/5 10 19 24", true},
	{"1997-08-05", "FREQ=WEEKLY;INTERVAL=2;COUNT=4;BYDAY=TU,SU;WKST=SU", "1997: 8/5 17 19 31", true},
	{"2007-01-15", "FREQ=MONTHLY;BYMONTHDAY=15,30;COUNT=5", "2007: 1/15 30 2/15 3/15 30", true},
}

func TestRFC5545Examples(t *testing.T) {
	ny := zone(t, "America/New_York")
	for _, c := range rfcExamples {
		t.Run(c.rule, func(t *testing.T) {
			r, err := ParseRRULE(c.rule, ny)
			if err != nil {
				t.Fatal(err)
			}
			s := Series{Start: day(t, c.start), Time: "09:00", TZ: ny.String(), Rule: &r, StartCounts: true}
			want := ds(c.want, "T09:00")
			limit := len(want)
			if c.finite {
				limit += 10
			}
			expect(t, first(t, s, limit), want...)

			// Export, import and storage as JSON keep the series.
			out, err := r.RRULE()
			if err != nil {
				t.Fatal(err)
			}
			again, err := ParseRRULE("RRULE:"+out, ny)
			if err != nil || !reflect.DeepEqual(r, again) {
				t.Errorf("round trip %q: %+v != %+v (%v)", out, again, r, err)
			}
			b, _ := json.Marshal(r)
			var stored Rule
			if err := json.Unmarshal(b, &stored); err != nil || !reflect.DeepEqual(r, stored) {
				t.Errorf("json %s: %v", b, err)
			}
			if r.Describe() == "" {
				t.Error("no description")
			}
		})
	}
}

func TestRFCFridayThirteenthWithExdate(t *testing.T) {
	ny := zone(t, "America/New_York")
	r, err := ParseRRULE("FREQ=MONTHLY;BYDAY=FR;BYMONTHDAY=13", ny)
	if err != nil {
		t.Fatal(err)
	}
	s := Series{Start: day(t, "1997-09-02"), Time: "09:00", TZ: ny.String(), Rule: &r, StartCounts: true, ExDates: []string{"1997-09-02T09:00"}}
	expect(t, first(t, s, 5), ds("1998: 2/13 3/13 11/13 1999: 8/13 2000: 10/13", "T09:00")...)
}

func TestUntilIsExact(t *testing.T) {
	prague := zone(t, "Europe/Prague")
	for _, c := range []struct {
		until string
		n     int
	}{
		{"20260330T060000Z", 3}, // 08:00 CEST, the instant of the third occurrence
		{"20260330T055959Z", 2},
		{"20260330T075900", 2}, // floating: local time
		{"20260330T080000", 3},
		{"20260330", 3},
	} {
		r, err := ParseRRULE("FREQ=DAILY;UNTIL="+c.until, prague)
		if err != nil {
			t.Fatal(err)
		}
		s := Series{Start: day(t, "2026-03-28"), Time: "08:00", TZ: "Europe/Prague", Rule: &r}
		if got := first(t, s, 9); len(got) != c.n {
			t.Errorf("%s: %v", c.until, got)
		}
	}
}

func TestSeriesRRULE(t *testing.T) {
	s := allDay(t, "2026-01-01", Rule{Freq: "daily", Until: &Date{2026, 3, 30}})
	if got, err := s.RRULE(); err != nil || got != "FREQ=DAILY;UNTIL=20260330" {
		t.Fatal(got, err)
	}
	// A timed series needs UNTIL in UTC.
	s.Time = "23:30"
	if got, err := s.RRULE(); err != nil || got != "FREQ=DAILY;UNTIL=20260330T215959Z" {
		t.Fatal(got, err)
	}
	allDaySeries := allDay(t, "2026-01-01", Rule{Freq: "daily", Until: &Date{2026, 3, 30}, UntilAt: &farFuture})
	if got, err := allDaySeries.RRULE(); err != nil || got != "FREQ=DAILY;UNTIL=20260330" {
		t.Fatal(got, err)
	}
	s.Rule = nil
	if _, err := s.RRULE(); err == nil {
		t.Fatal("no rule")
	}
}

func TestParseRejects(t *testing.T) {
	prague := zone(t, "Europe/Prague")
	for in, mention := range map[string]string{
		"":                                  "FREQ",
		"INTERVAL=2":                        "FREQ",
		"FREQ=SECONDLY":                     "SECONDLY",
		"FREQ=MINUTELY;INTERVAL=15":         "MINUTELY",
		"FREQ=HOURLY":                       "HOURLY",
		"FREQ=DAILY;BYHOUR=9":               "BYHOUR",
		"FREQ=DAILY;BYMINUTE=0":             "BYMINUTE",
		"FREQ=DAILY;BYSECOND=0":             "BYSECOND",
		"FREQ=YEARLY;BYWEEKNO=20":           "BYWEEKNO",
		"FREQ=YEARLY;BYYEARDAY=1":           "BYYEARDAY",
		"FREQ=YEARLY;RSCALE=CHINESE":        "RSCALE",
		"FREQ=DAILY;X-FOO=1":                "X-FOO",
		"FREQ=DAILY;FREQ=WEEKLY":            "FREQ",
		"FREQ=DAILY;COUNT=0":                "COUNT",
		"FREQ=DAILY;COUNT=x":                "COUNT",
		"FREQ=DAILY;INTERVAL=0":             "INTERVAL",
		"FREQ=DAILY;UNTIL=tomorrow":         "UNTIL",
		"FREQ=DAILY;COUNT=1;UNTIL=20260101": "",
		"FREQ=DAILY;BYDAY=1MO":              "",
		"FREQ=WEEKLY;BYMONTHDAY=1":          "",
		"FREQ=MONTHLY;BYSETPOS=1":           "",
		"FREQ=MONTHLY;BYMONTHDAY=0":         "",
		"FREQ=MONTHLY;BYDAY=XX":             "",
		"FREQ=MONTHLY;BYMONTH=13":           "",
		"FREQ=WEEKLY;WKST=XX":               "",
		"FREQ=DAILY;;=":                     "",
	} {
		_, err := ParseRRULE(in, prague)
		if !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), mention) {
			t.Errorf("%q: %v", in, err)
		}
	}
}

func TestRRULEExport(t *testing.T) {
	for _, c := range []struct {
		rule Rule
		want string // empty: no RFC form
	}{
		{Rule{Freq: "yearly", YearDates: []string{"04-01", "11-01"}}, "FREQ=YEARLY;BYMONTH=4,11;BYMONTHDAY=1"},
		{Rule{Freq: "yearly", YearDates: []string{"04-15", "04-01"}}, "FREQ=YEARLY;BYMONTH=4;BYMONTHDAY=1,15"},
		{Rule{Freq: "yearly", YearDates: []string{"04-01", "11-02"}}, ""},
		{Rule{Freq: "weekly", WeekParity: "even"}, ""},
		{Rule{Freq: "weekly", Interval: 2, Weekdays: []string{"tu"}, WeekStart: "su", Count: 3}, "FREQ=WEEKLY;INTERVAL=2;COUNT=3;BYDAY=TU;WKST=SU"},
		{Rule{Freq: "monthly", Weekdays: []string{"-1fr"}, Interval: 1, WeekStart: "mo"}, "FREQ=MONTHLY;BYDAY=-1FR"},
	} {
		got, err := c.rule.RRULE()
		if c.want == "" {
			if !errors.Is(err, domain.ErrInvalid) {
				t.Errorf("%+v: %q %v", c.rule, got, err)
			}
		} else if got != c.want || err != nil {
			t.Errorf("%+v: %q %v", c.rule, got, err)
		}
	}
}
