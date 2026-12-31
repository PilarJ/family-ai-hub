package inventory_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"familyhub/internal/assets"
	"familyhub/internal/famtest"
	"familyhub/internal/inventory"
)

func TestAssetIsToldOnlyWithItsReadTool(t *testing.T) {
	w := famtest.New(t, catalog)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Modrá Octavia", "space": "family"})
	key := add(w, "adam", "Klíč od auta", "thing", "", args{"asset": car.ID})
	w.IDs["bara"].Principal.AllowedTools = []string{"inventory_get", "inventory_find"}
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, w.IDs["bara"].Principal.AllowedTools)
	w.Must(err)
	for op, a := range map[string]args{"inventory_get": {"id": key}, "inventory_find": {"query": "klíč"}} {
		raw, err := json.Marshal(famtest.Do[any](w, "bara", op, a))
		w.Must(err)
		if strings.Contains(string(raw), car.ID) {
			t.Errorf("%s: %s", op, raw)
		}
	}
}

// Nine in the morning stays nine on the day the clocks change.
func TestReturnReminderOnTheDayOfTheTimeChange(t *testing.T) {
	w := famtest.New(t, catalog)
	drill := add(w, "adam", "Vrtačka", "thing", "")
	got := famtest.Do[inventory.Saved](w, "adam", "inventory_lend", args{"item": drill, "to": "Soused", "return_on": "2027-03-28"})
	var at time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT at FROM notices WHERE object_id=$1`, drill).Scan(&at))
	if want := famtest.Local(t, "2027-03-28 09:00"); !at.Equal(want) {
		t.Errorf("planned at %v, want %v (%+v)", at, want, got.Reminder)
	}
}
