package energy

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// Z91: intervals of a list never share time. The same one twice counts once;
// two that differ and overlap make the list say nothing. The walk below goes
// minute by minute and shares no code with the parser.
func TestSeriesNeverCountsATimeTwice(t *testing.T) {
	origin := time.Date(2027, 1, 1, 22, 0, 0, 0, time.UTC)
	type item struct {
		from, to int // minutes; to 0 = the list says no end
		v        float64
	}
	for seed := range 3000 {
		r := rand.New(rand.NewPCG(uint64(seed), 91))
		var items []item
		for range 1 + r.IntN(5) {
			x := item{from: 30 * r.IntN(8), v: float64(1 + r.IntN(2))}
			x.to = x.from + 30*(1+r.IntN(3))
			if len(items) > 0 && r.IntN(4) == 0 {
				x = items[r.IntN(len(items))]
			}
			items = append(items, x)
		}
		bad := false
		minutes := map[int]float64{}
		seen := map[item]bool{}
		var list []map[string]any
		for _, x := range items {
			list = append(list, map[string]any{"value": x.v, "start": origin.Add(time.Duration(x.from) * time.Minute).Format(time.RFC3339),
				"end": origin.Add(time.Duration(x.to) * time.Minute).Format(time.RFC3339)})
			if seen[x] {
				continue
			}
			seen[x] = true
			for m := x.from; m < x.to; m++ {
				if _, taken := minutes[m]; taken {
					bad = true
				}
				minutes[m] = x.v
			}
		}
		raw, err := json.Marshal(list)
		if err != nil {
			t.Fatal(err)
		}
		points, err := ParseSeries(raw, "")
		if bad != (err != nil) {
			t.Fatalf("seed %d: overlap %v, got %v: %v", seed, bad, err, items)
		}
		var want, got float64
		for _, v := range minutes {
			want += v
		}
		for _, p := range points {
			got += p.V * p.To.Sub(p.From).Minutes()
		}
		if err == nil && math.Abs(want-got) > 1e-6 {
			t.Fatalf("seed %d: sum %v, by minutes %v: %v", seed, got, want, items)
		}
	}
	// Without ends the next beginning closes an interval; two values for one
	// beginning leave none to choose.
	for raw, ok := range map[string]bool{
		`[{"start":"2027-01-01T22:00:00Z","value":1},{"start":"2027-01-01T22:00:00Z","value":1},{"start":"2027-01-01T23:00:00Z","value":1}]`: true,
		`[{"start":"2027-01-01T22:00:00Z","value":1},{"start":"2027-01-01T22:00:00Z","value":2},{"start":"2027-01-01T23:00:00Z","value":1}]`: false,
		`{"2027-01-01T22:00:00Z":1,"2027-01-01T23:00:00+01:00":1,"2027-01-01T23:00:00Z":1}`:                                                  true,
		`{"2027-01-01T22:00:00Z":1,"2027-01-01T23:00:00+01:00":2,"2027-01-01T23:00:00Z":1}`:                                                  false,
	} {
		points, err := ParseSeries([]byte(raw), "")
		if ok != (err == nil) || ok && len(points) != 2 {
			t.Errorf("%s: %v %v", raw, points, err)
		}
	}
}

// S7: a row without a value is a hole, and it still says how long the intervals
// are. Whatever values are missing, what is left is exactly their quarters.
func TestSeriesWithoutAValueLeavesAHole(t *testing.T) {
	origin := time.Date(2027, 1, 1, 22, 0, 0, 0, time.UTC)
	for seed := range 2000 {
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		byTime, ends := r.IntN(2) == 0, r.IntN(2) == 0
		n := 3 + r.IntN(8)
		var list []map[string]any
		dict := map[string]any{}
		want := map[time.Time]bool{}
		for i := range n {
			from := origin.Add(time.Duration(i) * 15 * time.Minute)
			var v any = 2.0
			if r.IntN(2) == 0 {
				v = []any{nil, "", "unavailable"}[r.IntN(3)]
			} else {
				want[from] = true
			}
			row := map[string]any{"start": from.Format(time.RFC3339), "value": v}
			if ends && !byTime {
				row["end"] = from.Add(15 * time.Minute).Format(time.RFC3339)
			}
			list = append(list, row)
			dict[from.Format(time.RFC3339)] = v
		}
		var in any = list
		if byTime {
			in = dict
		}
		raw, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		points, err := ParseSeries(raw, "")
		if (err != nil) != (len(want) == 0) {
			t.Fatalf("seed %d: %v %s", seed, err, raw)
		}
		if len(points) != len(want) {
			t.Fatalf("seed %d: %v from %s", seed, points, raw)
		}
		for _, p := range points {
			if !want[p.From] || p.To.Sub(p.From) != 15*time.Minute {
				t.Fatalf("seed %d: %v from %s", seed, p, raw)
			}
		}
	}
}
