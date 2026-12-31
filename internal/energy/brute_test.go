package energy

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// house is a random small question in whole quarter hours, and what a plain
// search over every combination of starts needs to know about it.
type house struct {
	in                  Inputs
	n, gap              int
	buy, sell, pv       []float64 // per quarter, NaN = not known
	base, total, phased float64   // phased 0 = no limit per phase
	busy                []int     // start of each confirmed run, minutes after noon
}

func (h *house) quarter(q int) time.Time { return day(12, 0).Add(time.Duration(q) * step) }

func randomHouse(r *rand.Rand) *house {
	h := &house{n: 3 + r.IntN(10), gap: r.IntN(3), base: float64(r.IntN(4)) * 0.5, total: float64(1 + r.IntN(5))}
	h.in = Inputs{From: day(12, 0), Deadline: h.quarter(h.n), Gap: time.Duration(h.gap) * step, Surplus: r.IntN(3) == 0,
		BaseKW: &h.base, TotalKW: &h.total, BatteryKWh: float64(r.IntN(12)) * 0.25, BatteryKW: float64(1 + r.IntN(5))}
	if r.IntN(2) == 0 { // asked in the middle of a quarter
		h.in.From = h.in.From.Add(-12345 * time.Millisecond)
	}
	if r.IntN(3) == 0 {
		h.phased = float64(2 + r.IntN(4))
		h.in.PhaseLimitKW = &h.phased
	}
	profile := func() (out []Segment) {
		for range 1 + r.IntN(2) {
			// Also shorter than a quarter hour and across its end.
			out = append(out, Segment{[]int{1, 4, 15, 20, 30}[r.IntN(5)], float64(1+r.IntN(6)) * 0.5})
		}
		return out
	}
	phase := func() string { return []string{"", "L1", "L2", "3f"}[r.IntN(4)] }
	for i := range 1 + r.IntN(3) {
		id := strconv.Itoa(i)
		h.in.Chain = append(h.in.Chain, Appliance{ID: id, Name: id, Phase: phase(), Profile: profile()})
	}
	// Confirmed runs, some of an appliance of the chain.
	for range r.IntN(3) {
		id := strconv.Itoa(r.IntN(6))
		q := r.IntN(h.n + 4)
		// A moved run begins at any minute.
		at := q * 15
		if r.IntN(2) == 0 {
			at += r.IntN(15)
		}
		h.busy = append(h.busy, at)
		h.in.Busy = append(h.in.Busy, Busy{Appliance{ID: id, Name: id, Phase: phase(), Profile: profile()},
			day(12, 0).Add(time.Duration(at) * time.Minute)})
	}
	series := func(points *[]Point, holes int, value func() float64) (out []float64) {
		for q := range h.n + 12 {
			v := value()
			if r.IntN(holes) == 0 {
				v = math.NaN()
			} else {
				*points = append(*points, Point{h.quarter(q), h.quarter(q + 1), v})
			}
			out = append(out, v)
		}
		return out
	}
	h.buy = series(&h.in.Buy, 25, func() float64 { return float64(r.IntN(9) - 1) })
	h.sell = series(&h.in.Sell, 25, func() float64 { return float64(r.IntN(5)) })
	h.pv = series(&h.in.PV, 25, func() float64 { return float64(r.IntN(4)) })
	return h
}

// at1 is what an appliance draws in its m-th minute.
func at1(a Appliance, m int) float64 {
	for _, s := range a.Profile {
		if m >= 0 && m < s.Minutes {
			return s.KW
		}
		m -= s.Minutes
	}
	return 0
}

// kw is the most it draws in its k-th quarter hour.
func kw(a Appliance, k int) (most float64) {
	for m := range 15 {
		most = max(most, at1(a, k*15+m))
	}
	return most
}

func length(a Appliance) (minutes int) {
	for _, s := range a.Profile {
		minutes += s.Minutes
	}
	return minutes
}

func quarters(a Appliance) int { return (length(a) + 14) / 15 }

// drawn is the most the confirmed runs may take during quarter q: of each the
// peak of its quarters that reach in.
func (h *house) drawn(q int) (sum float64, phase [3]float64) {
	for i, b := range h.in.Busy {
		var v float64
		for k := range quarters(b.Appliance) {
			if from := h.busy[i] + k*15; from < (q+1)*15 && from+15 > q*15 {
				v = max(v, kw(b.Appliance, k))
			}
		}
		sum += v
		for p := range 3 {
			phase[p] += phaseShare(b.Appliance.Phase, p, v)
		}
	}
	return sum, phase
}

// running is what they take in one minute after noon.
func (h *house) running(minute int) (sum float64) {
	for i, b := range h.in.Busy {
		sum += at1(b.Appliance, minute-h.busy[i])
	}
	return sum
}

// over is what the grid limit leaves to the battery.
func (h *house) over(q int, load float64) float64 {
	sun := 0.0
	if q >= 0 && !math.IsNaN(h.pv[q]) {
		sun = h.pv[q]
	}
	return max(0, h.base+load-h.total-sun)
}

// without is what one quarter takes of the battery without the chain.
func (h *house) without(q int) float64 {
	sum, _ := h.drawn(q)
	if sum == 0 {
		return min(h.over(q, 0), h.in.BatteryKW)
	}
	return h.over(q, sum)
}

type chain struct {
	starts        []int
	cost, surplus float64
	priced        bool
}

// try judges one combination of starts from the beginning.
func (h *house) try(starts []int) (c chain, ok bool) {
	c = chain{starts: slices.Clone(starts), priced: true}
	var extra float64
	end := 0
	for i, a := range h.in.Chain {
		s := starts[i]
		end = s + quarters(a)
		for k := range quarters(a) {
			q, v := s+k, kw(a, k)
			for j, b := range h.in.Busy {
				if b.Appliance.ID == a.ID && h.busy[j] < (q+1)*15 && h.busy[j]+quarters(b.Appliance)*15 > q*15 {
					return c, false
				}
			}
			sum, phase := h.drawn(q)
			if h.phased > 0 {
				for p := range 3 {
					if phase[p]+phaseShare(a.Phase, p, v) > h.phased+1e-9 {
						return c, false
					}
				}
			}
			need := h.over(q, sum+v)
			if more := need - h.without(q); more > 1e-9 {
				if need > h.in.BatteryKW+1e-9 {
					return c, false
				}
				extra += more * stepHour
			}
			// Money and own production minute by minute.
			sun, buy, sell := h.pv[q], h.buy[q], h.sell[q]
			for m := range 15 {
				if k*15+m >= length(a) {
					break
				}
				v := at1(a, k*15+m)
				used := 0.0
				if !math.IsNaN(sun) {
					used = min(v, max(0, sun-h.base-h.running(q*15+m)))
					c.surplus += used / 60
				}
				switch {
				case !h.in.Surplus:
					c.cost += v / 60 * buy
				case math.IsNaN(sun) || used > 0 && math.IsNaN(sell):
					c.priced = false
				case used > 0:
					c.cost += ((v-used)*buy + used*sell) / 60
				default:
					c.cost += v / 60 * buy
				}
				c.priced = c.priced && !math.IsNaN(buy)
			}
		}
	}
	if extra <= 1e-9 {
		return c, true
	}
	for i, b := range h.in.Busy {
		end = max(end, (h.busy[i]+quarters(b.Appliance)*15+14)/15)
	}
	all := extra
	// The part of the running quarter that is left.
	if early := day(12, 0).Sub(h.in.From); early > 0 {
		// The forecast says nothing about the quarter before noon.
		all += min(h.over(-1, 0), h.in.BatteryKW) * early.Hours()
	}
	for q := range end {
		all += h.without(q) * stepHour
	}
	return c, all <= h.in.BatteryKWh+1e-9
}

// every lists all chains that can be done, the sooner first.
func (h *house) every() (out []chain) {
	starts := make([]int, len(h.in.Chain))
	var next func(i, from int)
	next = func(i, from int) {
		if i == len(starts) {
			if c, ok := h.try(starts); ok {
				out = append(out, c)
			}
			return
		}
		for s := from; s+quarters(h.in.Chain[i]) <= h.n; s++ {
			starts[i] = s
			next(i+1, s+quarters(h.in.Chain[i])+h.gap)
		}
	}
	next(0, 0)
	return out
}

// Z62: the best is the cheapest that can be done, the nearest the soonest one.
// HUB_SEEDS=n runs that many random houses instead of the fixed ones.
func TestPlanAgainstEveryCombination(t *testing.T) {
	seeds := 3000
	if n, err := strconv.Atoi(os.Getenv("HUB_SEEDS")); err == nil {
		seeds = n
	}
	for seed := range seeds {
		h := randomHouse(rand.New(rand.NewPCG(uint64(seed), 62)))
		all, got := h.every(), Plan(h.in)
		fail := func(format string, a ...any) {
			t.Helper()
			t.Fatalf("seed %d: %s\n%+v\nbusy %v base %v total %v", seed, fmt.Sprintf(format, a...), h.in, h.busy, h.base, h.total)
		}
		if len(all) == 0 {
			if got.Best != nil || got.Nearest != nil {
				fail("nothing can be done, planned %v", got.Best)
			}
			continue
		}
		if got.Best == nil || got.Nearest == nil {
			fail("%d chains can be done, none planned", len(all))
		}
		starts := func(w *Window) (out []int) {
			for _, r := range w.Runs {
				out = append(out, int(r.Start.Sub(day(12, 0))/step))
			}
			return out
		}
		if !slices.Equal(starts(got.Nearest), all[0].starts) {
			fail("nearest %v, the soonest is %v", starts(got.Nearest), all[0].starts)
		}
		// The score of the plan: the price, or with none the own production.
		priced := slices.ContainsFunc(all, func(c chain) bool { return c.priced })
		score := func(c chain) float64 {
			switch {
			case !priced:
				return -c.surplus
			case c.priced:
				return c.cost
			}
			return math.Inf(1)
		}
		check := func(what string, w *Window, from []chain) {
			t.Helper()
			i := slices.IndexFunc(from, func(c chain) bool { return slices.Equal(c.starts, starts(w)) })
			if i < 0 {
				fail("%s %v cannot be done", what, starts(w))
			}
			for _, c := range from {
				if score(c) < score(from[i])-1e-9 {
					fail("%s %v for %v, %v gives %v", what, from[i].starts, score(from[i]), c.starts, score(c))
				}
				if c.starts[0] < from[i].starts[0] && score(c) <= score(from[i])+1e-9 {
					fail("%s %v, as good and sooner is %v", what, from[i].starts, c.starts)
				}
			}
		}
		check("best", got.Best, all)
		// The alternative: an hour away first, then another first start, then the
		// same one followed differently; priced ones first. None only when there
		// is nothing else to do.
		best := starts(got.Best)
		tier := func(c chain) int {
			switch {
			case slices.Equal(c.starts, best):
				return 3
			case max(c.starts[0]-best[0], best[0]-c.starts[0]) >= altDistance:
				return 0
			case c.starts[0] != best[0]:
				return 1
			}
			return 2
		}
		production := func(c chain) float64 { return -c.surplus }
		var far []chain
		by := score
		for _, s := range []func(chain) float64{score, production} {
			for t := 0; t < 3 && len(far) == 0; t++ {
				far, by = slices.DeleteFunc(slices.Clone(all), func(c chain) bool { return tier(c) != t || math.IsInf(s(c), 1) }), s
			}
			if len(far) > 0 {
				break
			}
		}
		switch {
		case len(far) == 0 && got.Alternative != nil:
			fail("alternative %v out of nothing", starts(got.Alternative))
		case len(far) > 0 && got.Alternative == nil:
			fail("no alternative, %v is one", far[0].starts)
		case len(far) > 0:
			score = by
			check("alternative", got.Alternative, far)
		}
	}
}

// fullDays is the heaviest reasonable question: two days of quarter hours, every
// price and every hour of the roof different, a tight limit and a battery that
// lasts for some chains only.
func fullDays(runs int) Inputs {
	r := rand.New(rand.NewPCG(uint64(runs), 7))
	base, total := 0.8, 3.0
	in := Inputs{From: day(12, 0), Deadline: day(12, 0).Add(48 * time.Hour), BaseKW: &base, TotalKW: &total,
		BatteryKWh: 6, BatteryKW: 5, Surplus: true}
	for q := range 192 {
		from := day(12, 0).Add(time.Duration(q) * step)
		in.Buy = append(in.Buy, Point{from, from.Add(step), 1 + 8*r.Float64()})
		in.Sell = append(in.Sell, Point{from, from.Add(step), 3 * r.Float64()})
		in.PV = append(in.PV, Point{from, from.Add(step), 4 * r.Float64()})
	}
	// Ten confirmed runs, every other one begun between two quarter hours.
	for i := range 10 {
		in.Busy = append(in.Busy, Busy{Appliance{ID: "busy" + strconv.Itoa(i), Profile: []Segment{{1, 1}, {119, 0.2}}},
			day(12, 0).Add(time.Duration(i)*4*time.Hour + time.Duration(i%2*7)*time.Minute)})
	}
	for i := range runs {
		id := strconv.Itoa(i)
		in.Chain = append(in.Chain, Appliance{ID: id, Name: id,
			Profile: []Segment{{30, 2 + r.Float64()}, {60, 0.3 + r.Float64()}, {30, 2 + 2*r.Float64()}}})
	}
	return in
}

func BenchmarkPlanTwoDays(b *testing.B) {
	for _, runs := range []int{3, 4, 6} {
		in := fullDays(runs)
		b.Run(fmt.Sprintf("%d runs", runs), func(b *testing.B) {
			for b.Loop() {
				if Plan(in).Best == nil {
					b.Fatal("no plan")
				}
			}
		})
	}
}

// Z62 as found: the cheapest follow-up to 16:00 does not fit the battery, the
// next one does and is the cheapest of all.
func TestDearerContinuationThatFitsTheBattery(t *testing.T) {
	quarter := func(values ...float64) (out []Point) {
		for i, v := range values {
			from := day(16, 0).Add(time.Duration(i) * step)
			out = append(out, Point{from, from.Add(step), v})
		}
		return out
	}
	run := Appliance{Profile: []Segment{{15, 1.5}}}
	a, b := run, run
	a.ID, b.ID = "a", "b"
	got := Plan(Inputs{From: day(16, 0), Deadline: day(16, 45), Chain: []Appliance{a, b}, Buy: quarter(1, 2, 10), PV: quarter(0, 0, 1),
		BaseKW: ptr(0.5), TotalKW: ptr(1), BatteryKWh: 0.25, BatteryKW: 1})
	if got.Best == nil || got.Nearest == nil {
		t.Fatal(got.Blocked)
	}
	for _, w := range []*Window{got.Best, got.Nearest} {
		if at := w.Runs[0].Start.Format("15:04 ") + w.Runs[1].Start.Format("15:04"); at != "16:00 16:30" {
			t.Error(at, *w.CostCZK)
		}
	}
}

// Z71: a confirmed run that draws much for one minute does not take the whole
// quarter's surplus; a run beginning between two minutes counts from then on.
func TestCostFollowsTheCourseOfConfirmedRuns(t *testing.T) {
	quarter := func(values ...float64) (out []Point) {
		for i, v := range values {
			from := day(16, 0).Add(time.Duration(i) * step)
			out = append(out, Point{from, from.Add(step), v})
		}
		return out
	}
	spike := Appliance{ID: "a", Profile: []Segment{{1, 2}, {14, 0.1}}}
	for name, c := range map[string]struct {
		start time.Duration
		cost  float64
	}{"on the quarter": {0, 0.13}, "between minutes": {12345 * time.Millisecond, 0.13}, "its full minute over": {-time.Minute, 0}} {
		got := Plan(Inputs{From: day(16, 0), Deadline: day(16, 30), Chain: []Appliance{{ID: "b", Profile: []Segment{{15, 1}}}},
			Busy: []Busy{{spike, day(16, 0).Add(c.start)}}, Buy: quarter(8, 4), Sell: quarter(0, 0), PV: quarter(2, 0),
			BaseKW: ptr(0.5), Surplus: true})
		if got.Best == nil || got.Best.Start.Format("15:04") != "16:00" || *got.Best.CostCZK != c.cost {
			t.Errorf("%s: %+v", name, got.Best)
		}
	}
}

// Z76: with no start an hour away, a nearer one is the alternative.
func TestNearAlternativeWhenNoneIsFar(t *testing.T) {
	for quarters, want := range map[int]string{1: "", 2: "12:15", 4: "12:15", 6: "13:00"} {
		var buy []Point
		for i := range quarters {
			from := day(12, 0).Add(time.Duration(i) * step)
			buy = append(buy, Point{from, from.Add(step), float64(i + 1)})
		}
		got := Plan(Inputs{From: day(12, 0), Deadline: day(12, 0).Add(time.Duration(quarters) * step),
			Chain: []Appliance{{Profile: []Segment{{15, 1}}}}, Buy: buy})
		alt := ""
		if got.Alternative != nil {
			alt = got.Alternative.Start.Format("15:04")
		}
		if alt != want {
			t.Errorf("%d quarters: alternative %q, want %q", quarters, alt, want)
		}
	}
}

// With one possible first start the alternative follows it differently, and the
// lines for people show where.
func TestAlternativeWithTheSameFirstStart(t *testing.T) {
	quarter := func(values ...float64) (out []Point) {
		for i, v := range values {
			from := day(12, 0).Add(time.Duration(i) * step)
			out = append(out, Point{from, from.Add(step), v})
		}
		return out
	}
	a := Appliance{ID: "a", Name: "a", Profile: []Segment{{15, 1}}}
	b := Appliance{ID: "b", Name: "b", Profile: []Segment{{15, 1}}}
	for name, buy := range map[string][]Point{"priced": quarter(1, 2, 3), "the other one has no price": quarter(1, 2)} {
		got := Plan(Inputs{From: day(12, 0), Deadline: day(12, 45), Chain: []Appliance{a, b}, Buy: buy,
			Busy: []Busy{{a, day(12, 15)}}})
		if got.Alternative == nil {
			t.Fatal(name, "no alternative")
		}
		var shown Advice
		if best, alt := shown.Line(got.Best), shown.Line(got.Alternative); !strings.Contains(best, "b 2026-12-30T12:15") ||
			!strings.Contains(alt, "a 2026-12-30T12:00") || !strings.Contains(alt, "b 2026-12-30T12:30") {
			t.Error(name, best, "/", alt)
		}
	}
}
