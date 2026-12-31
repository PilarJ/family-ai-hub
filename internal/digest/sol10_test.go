package digest_test

import (
	"slices"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/famtest"
)

// S15: a service that cannot be judged, such as one by kilometres with no
// reading, is not "nothing waits". Whoever sees the plan hears that the summary
// is not whole, and only they.
func TestAServiceThatCannotBeJudgedMakesTheSummaryIncomplete(t *testing.T) {
	for _, c := range []struct {
		name, space         string
		quiet               bool
		mine, hers, familys bool // whose summary is not whole
		sections            []string
	}{
		{name: "of the family", space: "family", mine: true, hers: true, familys: true},
		{name: "private", space: "", mine: true},
		{name: "quiet", space: "family", quiet: true, mine: true, hers: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Auto", "space": c.space, "quiet": c.quiet})
			famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": car.ID, "work": "výměna oleje", "every_km": 15000, "next_km": 90000})
			sections := c.sections
			if sections == nil {
				sections = []string{"service"}
			}
			for _, who := range []struct {
				who, audience string
				want          bool
			}{{"adam", "", c.mine}, {"bara", "", c.hers}, {"adam", "family", c.familys}} {
				famtest.Do[any](w, who.who, "digest_settings_set", args{"sections": sections})
				d := get(w, who.who, who.audience)
				if d.Incomplete != who.want || who.want != slices.Contains(d.Failed, "majetek") {
					t.Errorf("%s %s: %v %v", who.who, who.audience, d.Incomplete, d.Failed)
				}
			}
			if c.sections != nil {
				return
			}
			for who, want := range map[string]bool{"adam": c.mine, "bara": c.hers} {
				for _, days := range []int{1, 7} {
					day := famtest.Do[agenda.Day](w, who, "agenda_get", args{"days": days})
					if slices.Contains(day.Missing, "asset_list") != want {
						t.Errorf("agenda of %s, %d days: %v", who, days, day.Missing)
					}
				}
			}
			// A day already over is not waiting for it.
			past := famtest.Do[agenda.Day](w, "adam", "agenda_get", args{"date": "2026-12-01"})
			if len(past.Missing) != 0 {
				t.Errorf("past: %v", past.Missing)
			}
		})
	}
}
