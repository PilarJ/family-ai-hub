package recur

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// randomSeries builds a valid series from a seed, biased towards DST hours.
func randomSeries(t testing.TB, seed uint64) Series {
	rng := rand.New(rand.NewPCG(seed, 7))
	pick := func(v ...string) string { return v[rng.IntN(len(v))] }
	r := Rule{Freq: pick("daily", "weekly", "monthly", "yearly"), Interval: rng.IntN(4)}
	days := []string{"mo", "tu", "we", "th", "fr", "sa", "su"}
	if rng.IntN(2) == 0 {
		r.Weekdays = []string{days[rng.IntN(7)], days[rng.IntN(7)]}
		if r.Freq == "monthly" && rng.IntN(2) == 0 {
			r.Weekdays = []string{pick("1", "-1", "5", "2") + days[rng.IntN(7)]}
		}
	}
	if r.Freq != "weekly" && rng.IntN(3) == 0 {
		r.MonthDays = []int{rng.IntN(31) + 1, -1}
	}
	if rng.IntN(4) == 0 {
		r.Months = []int{rng.IntN(12) + 1, rng.IntN(12) + 1}
	}
	if (r.Weekdays != nil || r.MonthDays != nil) && rng.IntN(4) == 0 {
		r.SetPos = []int{[]int{1, -1, 2}[rng.IntN(3)]}
	}
	if r.Freq == "weekly" && r.Interval < 2 && rng.IntN(3) == 0 {
		r.WeekParity = pick("even", "odd")
	}
	r.WeekStart = pick("", "su", "th")
	start := Date{2025, 1, 1}.AddDays(rng.IntN(900))
	switch rng.IntN(3) {
	case 0:
		r.Count = rng.IntN(30) + 1
	case 1:
		u := start.AddDays(rng.IntN(900))
		r.Until = &u
	}
	s := Series{Start: start, TZ: pick("Europe/Prague", "America/Havana", "Australia/Lord_Howe"), Rule: &r,
		Time: pick("", "00:00", "00:30", "02:15", "02:30", "23:59"), StartCounts: rng.IntN(2) == 0}
	if err := r.Validate(); err != nil {
		t.Fatalf("seed %d: %+v: %v", seed, r, err)
	}
	full, err := s.Between(farPast, farFuture, 20)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	for i, o := range full {
		if i%5 == 2 {
			s.ExDates = append(s.ExDates, o.Key)
		}
		if i%7 == 3 {
			extra := o.Date.AddDays(1).String()
			if s.Time != "" {
				extra += "T" + s.Time
			}
			s.RDates = append(s.RDates, extra)
		}
	}
	return s
}

func checkSeries(t testing.TB, seed uint64, skip int) {
	s := randomSeries(t, seed)
	full, err := s.Between(farPast, farFuture, 60)
	if err != nil {
		t.Fatalf("seed %d: %v", seed, err)
	}
	if len(full) == 0 {
		return
	}
	// Repeated Next walks exactly the same list.
	var walked []Occurrence
	for after := farPast; len(walked) < len(full); {
		o, ok, err := s.Next(after)
		if err != nil || !ok {
			break
		}
		walked, after = append(walked, o), o.At
	}
	if !slices.Equal(walked, full) {
		t.Fatalf("seed %d %+v %+v:\nnext    %v\nbetween %v", seed, s, *s.Rule, keys(walked), keys(full))
	}
	for i := 1; i < len(full); i++ {
		if !full[i].At.After(full[i-1].At) {
			t.Fatalf("seed %d: not sorted %v", seed, keys(full))
		}
	}
	// A window in the middle (which skips ahead) agrees with the full walk.
	i := skip % len(full)
	window, err := s.Between(full[i].At, full[len(full)-1].At.Add(time.Second), 60)
	if err != nil || !slices.Equal(window, full[i:]) {
		t.Fatalf("seed %d %+v: window from %d\n%v\n%v", seed, *s.Rule, i, keys(window), keys(full[i:]))
	}
	n, ok, err := s.NextAfterKey(full[i].Key)
	if err != nil || (i+1 < len(full) && (!ok || n != full[i+1])) {
		t.Fatalf("seed %d: after %s got %v %v %v", seed, full[i].Key, n, ok, err)
	}
	// Both halves of a split add up to the whole.
	before, after, err := s.SplitAt(full[i].Key)
	if err != nil {
		t.Fatalf("seed %d: split %s: %v", seed, full[i].Key, err)
	}
	b, err1 := before.Between(farPast, farFuture, 60)
	a, err2 := after.Between(farPast, farFuture, 60-i)
	if err1 != nil || err2 != nil || !slices.Equal(append(b, a...), full) {
		t.Fatalf("seed %d %+v %+v: split at %s\nbefore %v\nafter  %v\nwhole  %v", seed, s, *s.Rule, full[i].Key, keys(b), keys(a), keys(full))
	}
}

func TestPropertyRandomSeries(t *testing.T) {
	for seed := range uint64(1500) {
		checkSeries(t, seed, int(seed*13))
	}
}

func FuzzSeries(f *testing.F) {
	for seed := range uint64(20) {
		f.Add(seed, uint16(seed))
	}
	f.Fuzz(func(t *testing.T, seed uint64, skip uint16) { checkSeries(t, seed, int(skip)) })
}

func FuzzParseRRULE(f *testing.F) {
	for _, c := range rfcExamples {
		f.Add(c.rule)
	}
	f.Fuzz(func(t *testing.T, in string) {
		r, err := ParseRRULE(in, time.UTC)
		if err != nil {
			return
		}
		r.Describe()
		s := Series{Start: Date{2026, 1, 1}, TZ: "UTC", Rule: &r, StartCounts: true}
		if _, err := s.Between(farPast, farFuture, 20); err != nil {
			t.Fatal(err)
		}
		if _, err := r.RRULE(); err != nil {
			t.Fatal(err)
		}
	})
}
