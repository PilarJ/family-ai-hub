package assets_test

import (
	"encoding/json"
	"strings"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/famtest"
)

// Who may not read the service history does not learn its IDs from a plan.
func TestPlanWithoutTheServiceHistory(t *testing.T) {
	w := famtest.New(t, catalog)
	car := add(w, "car", "Modrá", args{"space": "family"})
	log := famtest.Do[assets.LogSaved](w, "adam", "service_log_create", args{"asset": car.ID, "work": "olej", "done_on": "2026-12-01"})
	plan(w, args{"asset": car.ID, "work": "olej", "every_months": 12})
	see := func() string {
		raw, err := json.Marshal([]any{famtest.Do[any](w, "bara", "maintenance_plan_list", nil), famtest.Do[any](w, "bara", "asset_get", args{"id": car.ID})})
		w.Must(err)
		return string(raw)
	}
	if !strings.Contains(see(), `"base_log"`) {
		t.Fatal("the plan does not name its last service")
	}
	tools := []string{"maintenance_plan_list", "asset_get"}
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, tools)
	w.Must(err)
	if got := see(); strings.Contains(got, `"base_log"`) || strings.Contains(got, log.Record.ID) {
		t.Errorf("%s", got)
	}
}
