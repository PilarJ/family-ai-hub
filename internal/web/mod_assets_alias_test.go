package web

import (
	"context"
	"net/http"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
)

type oneSensor struct{}

func (oneSensor) Aliases(context.Context, *domain.Identity) ([]domain.HomeState, error) {
	return []domain.HomeState{{Alias: "tachometr", Label: "Tachometr auta"}}, nil
}

func (oneSensor) Read(context.Context, *domain.Identity, string) (domain.HomeState, error) {
	return domain.HomeState{}, domain.ErrNotFound
}

// Z12: the counters of a car are bound to approved sensors from the web.
func TestAssetSensorsFromTheWeb(t *testing.T) {
	a, w := moduleApp(t)
	w.Runner.Env.Home = oneSensor{}
	has(t, a.status(a.get("adam", "/assets"), http.StatusOK), `name="odometer_alias"`, `name="hours_alias"`, `value="tachometr"`)
	a.status(a.post("adam", "/assets", "type", "car", "name", "Octavia", "space", "family", "odometer_alias", "tachometr", "request_id", "w1"),
		http.StatusSeeOther)
	get := func() assets.Asset {
		return famtest.Do[assets.List](w, "adam", "asset_list", nil).Items[0]
	}
	car := get()
	page := "/assets/" + car.ID
	if car.KmAlias != "tachometr" {
		t.Fatalf("created: %+v", car)
	}
	has(t, a.status(a.get("adam", page), http.StatusOK), `value="tachometr" selected`)
	a.status(a.post("adam", page, "name", "Octavia", "odometer_alias", "", "hours_alias", "tachometr"), http.StatusSeeOther)
	if car = get(); car.KmAlias != "" || car.HoursAlias != "tachometr" {
		t.Fatalf("changed: %+v", car)
	}
	a.status(a.post("adam", page, "name", "Octavia", "odometer_alias", "cizi"), http.StatusBadRequest)
	// A binding whose sensor is not offered any more does not block other changes.
	_, err := w.Pool.Exec(context.Background(), `UPDATE assets SET km_alias='zmizely'`)
	w.Must(err)
	has(t, a.status(a.get("adam", page), http.StatusOK), `value="zmizely" selected`)
	a.status(a.post("adam", page, "name", "Octavie", "odometer_alias", "zmizely", "hours_alias", "tachometr"), http.StatusSeeOther)
}
