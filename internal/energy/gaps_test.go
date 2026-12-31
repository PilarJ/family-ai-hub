package energy_test

import (
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"familyhub/internal/energy"
	"familyhub/internal/famtest"
)

// Z92: a list with a hole anywhere before the deadline is told of, and the
// recommendation is then never called complete.
// HUB_SEEDS=n runs that many lists instead of the fixed ones.
func TestHoleInAListIsNeverCompleteData(t *testing.T) {
	seeds := 25
	if n, err := strconv.Atoi(os.Getenv("HUB_SEEDS")); err == nil {
		seeds = n
	}
	w, h := setup(t)
	r := rand.New(rand.NewPCG(92, 92))
	// quarters from 19:00 to midnight, some of them left out
	list := func(value float64, holes int) (out []any, whole bool) {
		left := map[int]bool{}
		for range holes {
			left[r.IntN(16)] = true // up to 23:00, the deadline
		}
		for i := range 20 {
			if left[i] {
				continue
			}
			from := time.Date(2026, 12, 30, 19, 15*i, 0, 0, famtest.Prague)
			out = append(out, map[string]any{"start": from.Format(time.RFC3339), "end": from.Add(15 * time.Minute).Format(time.RFC3339), "value": value})
		}
		return out, len(left) == 0
	}
	ask := args{"appliances": []string{"pračka"}, "deadline": "23:00"}
	for seed := range seeds {
		var whole [3]bool
		for i, x := range []struct {
			alias, unit, told string
			value             float64
		}{{"buy", "CZK/kWh", "nákupní ceny", 2}, {"sell", "CZK/kWh", "výkupní ceny", 1}, {"forecast", "kW", "předpovědi FVE", 1}} {
			values, full := list(x.value, r.IntN(3))
			h.set(x.alias, state{value: "1", unit: x.unit, series: values})
			whole[i] = full
		}
		a := famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
		missing := strings.Join(a.Missing, ";")
		for i, told := range []string{"nákupní ceny", "výkupní ceny", "předpovědi FVE"} {
			// With no priced window the surplus is not used.
			if i > 0 && (a.Best == nil || a.Best.CostCZK == nil) {
				continue
			}
			if strings.Contains(missing, told) == whole[i] {
				t.Fatalf("list %d, %s whole %v: %q", seed, told, whole[i], missing)
			}
		}
		rec := famtest.Do[energy.Recommendation](w, "adam", "energy_recommendation", ask)
		if all := whole[0] && whole[1] && whole[2]; rec.Available && (rec.Data == "complete") != all {
			t.Fatalf("list %d, whole %v: %s %q", seed, whole, rec.Data, missing)
		}
	}
}

// Z91: a forecast that contradicts itself is not summed, and it is said why.
func TestOverlappingForecastIsNotSummed(t *testing.T) {
	w, h := setup(t)
	h.set("forecast", state{value: "0", unit: "kW", series: []any{
		map[string]any{"start": "2026-12-30T22:00:00+01:00", "end": "2026-12-31T00:00:00+01:00", "value": 1.0},
		map[string]any{"start": "2026-12-30T23:00:00+01:00", "end": "2026-12-31T00:00:00+01:00", "value": 1.0}}})
	s := famtest.Do[energy.Status](w, "adam", "energy_status", args{})
	if !s.Incomplete || s.ForecastKWh != nil || strings.Contains(s.Outlook, "z FVE") || !strings.Contains(strings.Join(s.Missing, ";"), "překrývají") {
		t.Fatalf("%+v", s)
	}
}
