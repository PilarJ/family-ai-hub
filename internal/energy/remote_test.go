package energy_test

import (
	"encoding/json"
	"strings"
	"testing"

	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/home"
)

// Z79: the public process, which only has what the private one stored, answers
// about the same data as the local one does.
func TestPublicProcessComputesTheSame(t *testing.T) {
	w, h := setup(t)
	private := w.Runner.Home.(*home.Service)
	ask := args{"appliances": []string{"pračka"}, "deadline": "23:00"}
	answer := func() string {
		t.Helper()
		s := famtest.Do[energy.Status](w, "adam", "energy_status", args{})
		for i := range s.Values {
			s.Values[i].MeasuredAt = nil
		}
		a := famtest.Do[energy.Advice](w, "adam", "energy_plan", ask)
		r := famtest.Do[energy.Recommendation](w, "adam", "energy_recommendation", ask)
		out, err := json.Marshal([]any{s, a, r})
		w.Must(err)
		return string(out)
	}
	local := answer()
	w.Must(private.Refresh(ctx))
	w.Runner.Home = h.public(nil)
	if remote := answer(); remote != local || !strings.Contains(remote, `"data":"complete"`) {
		t.Fatalf("local  %s\nremote %s", local, remote)
	}
	// A list of another attribute of the same entity is not the one asked for.
	w.Runner.Home = h.public(func(e []home.Entity) []home.Entity {
		for i := range e {
			e[i].Attribute = "another"
		}
		return e
	})
	if a := famtest.Do[energy.Advice](w, "adam", "energy_plan", ask); a.Best != nil && a.Best.CostCZK != nil {
		t.Fatalf("priced by a list nobody mapped: %+v", a)
	}
	// And an old one is as stale as the value it came with.
	w.Runner.Home = h.public(nil)
	_, err := w.Pool.Exec(ctx, `UPDATE home_states SET fetched_at = fetched_at - interval '1 hour'`)
	w.Must(err)
	if a := famtest.Do[energy.Advice](w, "adam", "energy_plan", ask); !strings.Contains(strings.Join(a.Missing, ";"), "zastaralá") {
		t.Fatalf("%+v", a)
	}
}
