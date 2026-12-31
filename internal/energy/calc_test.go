package energy

import (
	"slices"
	"testing"
	"time"
)

func day(h, m int) time.Time { return time.Date(2026, 12, 30, h, m, 0, 0, time.UTC) }

// hours makes one point per hour from 12:00.
func hours(values ...float64) []Point {
	var out []Point
	for i, v := range values {
		out = append(out, Point{day(12+i, 0), day(13+i, 0), v})
	}
	return out
}

func ptr(v float64) *float64 { return &v }

func washer(phase string) Appliance {
	return Appliance{Name: "pračka", Phase: phase, Profile: []Segment{{60, 2}}}
}

var dryer = Appliance{Name: "sušička", Profile: []Segment{{60, 1}}}

func TestPlan(t *testing.T) {
	type want struct {
		best, nearest, alt string // start times of the runs, "" = none
		cost, nearestCost  *float64
		blocked            []string
	}
	starts := func(w *Window) string {
		if w == nil {
			return ""
		}
		out := ""
		for _, r := range w.Runs {
			out += r.Start.Format("15:04 ")
		}
		return out[:len(out)-1]
	}
	price := hours(5, 1, 3, 4)
	tests := []struct {
		name string
		in   Inputs
		want want
	}{
		{"cheapest hour", Inputs{Deadline: day(16, 0), Chain: []Appliance{washer("")}, Buy: price},
			want{best: "13:00", nearest: "12:00", alt: "14:00", cost: ptr(2), nearestCost: ptr(10)}},
		{"negative price earns", Inputs{Deadline: day(14, 0), Chain: []Appliance{washer("")}, Buy: hours(1, -2)},
			want{best: "13:00", nearest: "12:00", alt: "12:00", cost: ptr(-4), nearestCost: ptr(2)}},
		// At noon the roof gives 2 kW, but selling it pays more than the night costs.
		{"expensive sale", Inputs{Deadline: day(14, 0), Chain: []Appliance{washer("")}, Buy: hours(5, 3), Sell: hours(6, 6),
			PV: hours(2, 0), BaseKW: ptr(0), Surplus: true},
			want{best: "13:00", nearest: "12:00", alt: "12:00", cost: ptr(6), nearestCost: ptr(12)}},
		{"cheap own production", Inputs{Deadline: day(14, 0), Chain: []Appliance{washer("")}, Buy: hours(5, 3), Sell: hours(1, 1),
			PV: hours(2, 0), BaseKW: ptr(0), Surplus: true},
			want{best: "12:00", nearest: "12:00", alt: "13:00", cost: ptr(2), nearestCost: ptr(2)}},
		{"wash then dry", Inputs{Deadline: day(17, 0), Chain: []Appliance{washer(""), dryer}, Buy: hours(5, 1, 4, 1, 3)},
			want{best: "13:00 15:00", nearest: "12:00 13:00", alt: "15:00 16:00", cost: ptr(3), nearestCost: ptr(11)}},
		// Gap of 90 minutes: washing ends at 14:00, drying starts 15:30 for 0,5×1 + 0,5×3.
		{"gap", Inputs{Deadline: day(17, 0), Chain: []Appliance{washer(""), dryer}, Gap: 90 * time.Minute, Buy: hours(5, 1, 4, 1, 3)},
			want{best: "13:00 15:30", nearest: "12:00 14:30", alt: "12:00 15:00", cost: ptr(4), nearestCost: ptr(12.5)}},
		// 15 min at 2 kW, 45 min at 0,2 kW: 0,5×1 + 0,15×1.
		{"load profile", Inputs{Deadline: day(14, 0), Chain: []Appliance{{Name: "p", Profile: []Segment{{15, 2}, {45, 0.2}}}},
			Buy: hours(10, 1)}, want{best: "13:00", nearest: "12:00", alt: "12:00", cost: ptr(0.65), nearestCost: ptr(6.5)}},
		{"minimum run", Inputs{Deadline: day(13, 0), Chain: []Appliance{{Name: "bojler", Profile: []Segment{{30, 2}}, MinRun: 60}},
			Buy: hours(3)}, want{best: "12:00", nearest: "12:00", cost: ptr(6), nearestCost: ptr(6)}},
		// 25 A × 230 V = 5,75 kW; phase L1 already draws 4 kW.
		{"one phase overloaded", Inputs{Deadline: day(14, 0), Chain: []Appliance{washer("L1")}, Buy: hours(1, 1),
			PhaseKW: [3]*float64{ptr(4), ptr(0), ptr(0)}, PhaseLimitKW: ptr(5.75)}, want{blocked: []string{"phase"}}},
		{"another phase free", Inputs{Deadline: day(13, 0), Chain: []Appliance{washer("L2")}, Buy: hours(1),
			PhaseKW: [3]*float64{ptr(4), ptr(0), ptr(0)}, PhaseLimitKW: ptr(5.75)},
			want{best: "12:00", nearest: "12:00", cost: ptr(2), nearestCost: ptr(2)}},
		// The boiler planned at 13:00 takes 4 kW of L2.
		{"planned appliance", Inputs{Deadline: day(15, 0), Chain: []Appliance{washer("L2")}, Buy: hours(5, 1, 3),
			Busy:         []Busy{{Appliance{Name: "bojler", Phase: "L2", Profile: []Segment{{60, 4}}}, day(13, 0)}},
			PhaseLimitKW: ptr(5.75)}, want{best: "14:00", nearest: "12:00", alt: "12:00", cost: ptr(6), nearestCost: ptr(10)}},
		{"total limit", Inputs{Deadline: day(13, 0), Chain: []Appliance{washer("")}, Buy: hours(1), BaseKW: ptr(2), TotalKW: ptr(3)},
			want{blocked: []string{"total"}}},
		{"battery above reserve covers it", Inputs{Deadline: day(13, 0), Chain: []Appliance{washer("")}, Buy: hours(1),
			BaseKW: ptr(2), TotalKW: ptr(3), BatteryKWh: 1, BatteryKW: 3},
			want{best: "12:00", nearest: "12:00", cost: ptr(2), nearestCost: ptr(2)}},
		{"battery too empty", Inputs{Deadline: day(13, 0), Chain: []Appliance{washer("")}, Buy: hours(1),
			BaseKW: ptr(2), TotalKW: ptr(3), BatteryKWh: 0.9, BatteryKW: 3}, want{blocked: []string{"total"}}},
		{"does not fit", Inputs{Deadline: day(13, 30), Chain: []Appliance{washer(""), dryer}}, want{blocked: []string{"time"}}},
		// Without any price: the most of the own production, no cost.
		{"no prices", Inputs{Deadline: day(15, 0), Chain: []Appliance{washer("")}, PV: hours(0, 3, 0), BaseKW: ptr(0)},
			want{best: "13:00", nearest: "12:00", alt: "12:00"}},
		{"prices end early", Inputs{Deadline: day(16, 0), Chain: []Appliance{washer("")}, Buy: hours(5, 4)},
			want{best: "13:00", nearest: "12:00", alt: "12:00", cost: ptr(8), nearestCost: ptr(10)}},
	}
	same := func(a, b *float64) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.From = day(12, 0)
			out := Plan(tc.in)
			got := want{best: starts(out.Best), nearest: starts(out.Nearest), alt: starts(out.Alternative), blocked: out.Blocked}
			if out.Best != nil {
				got.cost, got.nearestCost = out.Best.CostCZK, out.Nearest.CostCZK
			}
			if got.best != tc.want.best || got.nearest != tc.want.nearest || got.alt != tc.want.alt ||
				!same(got.cost, tc.want.cost) || !same(got.nearestCost, tc.want.nearestCost) ||
				(tc.want.blocked != nil && !slices.Equal(got.blocked, tc.want.blocked)) {
				t.Errorf("got %+v cost %v/%v\nwant %+v", got, deref(got.cost), deref(got.nearestCost), tc.want)
			}
		})
	}
}

func deref(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

// The night of a clock change has 23 or 25 hourly prices and as many real hours.
func TestClockChangeDays(t *testing.T) {
	prague, err := time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		date  time.Time
		hours int
	}{
		{time.Date(2027, 3, 28, 0, 0, 0, 0, prague), 23},
		{time.Date(2027, 10, 31, 0, 0, 0, 0, prague), 25},
	} {
		end := tc.date.AddDate(0, 0, 1)
		raw := "{"
		for h := tc.date; h.Before(end); h = h.Add(time.Hour) {
			if raw != "{" {
				raw += ","
			}
			raw += `"` + h.Format(time.RFC3339) + `": 1`
		}
		points, err := ParseSeries([]byte(raw+"}"), "")
		if err != nil || len(points) != tc.hours {
			t.Fatalf("%v: %d points, %v", tc.date, len(points), err)
		}
		for i, p := range points {
			if p.To.Sub(p.From) != time.Hour || (i > 0 && !p.From.Equal(points[i-1].To)) {
				t.Fatalf("%v: interval %d is %v–%v", tc.date, i, p.From, p.To)
			}
		}
		long := Appliance{Name: "n", Profile: []Segment{{tc.hours * 60, 1}}}
		out := Plan(Inputs{From: tc.date, Deadline: end, Chain: []Appliance{long}, Buy: points})
		if out.Best == nil || *out.Best.CostCZK != float64(tc.hours) || !out.Best.End.Equal(end) {
			t.Fatalf("%v: %+v", tc.date, out.Best)
		}
	}
}

func TestSeriesAndUnits(t *testing.T) {
	// Quarter hours with a hole, numbers as text, one unusable value.
	points, err := ParseSeries([]byte(`[{"start":"2026-12-30T10:00:00+01:00","price":"100"},
		{"start":"2026-12-30T10:15:00+01:00","price":-5},{"start":"2026-12-30T10:30:00+01:00","price":null},
		{"start":"2026-12-30T11:00:00+01:00","price":7}]`), "")
	if err != nil || len(points) != 3 {
		t.Fatal(points, err)
	}
	if points[1].V != -5 || points[1].To.Sub(points[1].From) != 15*time.Minute || points[2].From.Sub(points[1].To) != 30*time.Minute {
		t.Errorf("%+v", points)
	}
	points, err = ParseSeries([]byte(`[{"from":"2026-12-30T10:00:00Z","to":"2026-12-30T11:00:00Z","mine":3}]`), "mine")
	if err != nil || points[0].V != 3 || points[0].To.Sub(points[0].From) != time.Hour {
		t.Fatal(points, err)
	}
	for _, bad := range []string{``, `"x"`, `[]`, `{"2026-12-30T10:00:00": 1}`, `{"2026-12-30T10:00:00Z": 1}`} {
		if _, err := ParseSeries([]byte(bad), ""); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, c := range []struct {
		got  func() (float64, error)
		want float64
		err  error
	}{
		{func() (float64, error) { return Power(1500, "W", 0, 0) }, 1.5, nil},
		{func() (float64, error) { return Power(500, "Wh", 0.25, 0) }, 2, nil},
		{func() (float64, error) { return Power(2, "kWh", 0.5, 0) }, 4, nil},
		{func() (float64, error) { return Power(10, "A", 0, 230) }, 2.3, nil},
		{func() (float64, error) { return Power(1, "kWh", 0, 0) }, 0, errUnit},
		{func() (float64, error) { return Price(100, "EUR/MWh", 25) }, 2.5, nil},
		{func() (float64, error) { return Price(2500, "Kč/MWh", 0) }, 2.5, nil},
		{func() (float64, error) { return Price(100, "EUR/MWh", 0) }, 0, errRate},
		{func() (float64, error) { return Price(3, "", 25) }, 0, errUnit},
	} {
		got, err := c.got()
		if err != c.err || (err == nil && got != c.want) {
			t.Error(got, err, "want", c.want, c.err)
		}
	}
}

// S44: a price that changes inside a quarter hour counts by its real length, and
// a hole inside it leaves the cost unknown.
func TestPriceWithinAQuarter(t *testing.T) {
	short := Appliance{Name: "n", Profile: []Segment{{15, 1}}}
	in := Inputs{From: day(12, 0), Deadline: day(12, 15), Chain: []Appliance{short},
		Buy: []Point{{day(12, 0), day(12, 5), 0}, {day(12, 5), day(12, 15), 12}}}
	if out := Plan(in); deref(out.Best.CostCZK) != 2.0 {
		t.Error("cost", deref(out.Best.CostCZK))
	}
	in.Buy = []Point{{day(12, 0), day(12, 5), 1}, {day(12, 10), day(12, 15), 1}}
	if out := Plan(in); out.Best.CostCZK != nil {
		t.Error("cost over a hole", *out.Best.CostCZK)
	}
	// Ten minutes of running need prices for ten minutes only.
	in.Chain = []Appliance{{Name: "n", Profile: []Segment{{10, 6}}}}
	in.Buy = []Point{{day(12, 0), day(12, 10), 1}}
	if out := Plan(in); deref(out.Best.CostCZK) != 1.0 {
		t.Error("short run", deref(out.Best.CostCZK))
	}
	// The forecast is split the same way: half of the quarter is own production.
	in = Inputs{From: day(12, 0), Deadline: day(12, 15), Chain: []Appliance{{Name: "n", Profile: []Segment{{15, 4}}}},
		Buy: hours(10), Sell: hours(2), BaseKW: ptr(0), Surplus: true,
		PV: []Point{{day(12, 0), day(12, 5), 4}, {day(12, 5), day(12, 15), 0}}}
	// 4 kW: 1/3 kWh sold price 2, 2/3 kWh bought at 10.
	if out := Plan(in); deref(out.Best.CostCZK) != 7.33 {
		t.Error("surplus", deref(out.Best.CostCZK))
	}
}

// S44, second wave: boundaries need not fall on whole minutes.
func TestPriceBoundaryWithinAMinute(t *testing.T) {
	at := func(seconds int) time.Time { return day(12, 0).Add(time.Duration(seconds) * time.Second) }
	in := Inputs{From: day(12, 0), Deadline: day(12, 15), Chain: []Appliance{{Name: "n", Profile: []Segment{{15, 1}}}},
		Buy: []Point{{at(0), at(30), 0}, {at(30), at(900), 12}}}
	if out := Plan(in); deref(out.Best.CostCZK) != 2.9 {
		t.Error("cost", deref(out.Best.CostCZK))
	}
	// A hole between two whole minutes.
	in.Buy = []Point{{at(0), at(70), 1}, {at(100), at(900), 1}}
	if out := Plan(in); out.Best.CostCZK != nil {
		t.Error("cost over a hole", *out.Best.CostCZK)
	}
}
