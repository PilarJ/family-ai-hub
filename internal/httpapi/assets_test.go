package httpapi

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
)

// Every operation of the garage over the interface a client uses.
func TestAssetsOverREST(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	d := newHub()
	d.auth.tokens = w.IDs
	d.deps.Modules = w.Runner
	h := NewPrivate(d.deps)

	call := func(method, path, body string) map[string]any {
		t.Helper()
		rec := do(h, method, path, "adam", body)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	id := call("POST", "/v1/assets", `{"type":"car","name":"Modrá Octavia","space":"family"}`)["id"].(string)
	call("GET", "/v1/assets?type=car", "")
	call("PATCH", "/v1/assets/"+id, `{"aliases":["modré auto"]}`)
	call("POST", "/v1/asset-readings", `{"asset":"modré auto","value":1000}`)
	log := call("POST", "/v1/service-logs", `{"asset":"modré auto","work":"výměna stěračů","amount":300,"currency":"CZK"}`)["record"].(map[string]any)["id"].(string)
	call("PATCH", "/v1/service-logs/"+log, `{"part":"přední"}`)
	call("GET", "/v1/service-logs?asset=modr%C3%A9+auto", "")
	call("GET", "/v1/service-last?asset=auto&work=st%C4%9Bra%C4%8De", "")
	plan := call("POST", "/v1/maintenance-plans", `{"asset":"auto","work":"olej","every_km":15000,"next_km":20000}`)["plan"].(map[string]any)["id"].(string)
	call("GET", "/v1/maintenance-plans", "")
	call("PATCH", "/v1/maintenance-plans/"+plan, `{"active":false}`)
	call("PUT", "/v1/asset-expiries", `{"asset":"auto","kind":"stk","valid_to":"2027-01-20"}`)
	call("GET", "/v1/asset-expiries?days=60", "")
	call("GET", "/v1/asset-costs?asset=auto", "")
	if due := call("GET", "/v1/asset-due?days=30", ""); due["expiries_count"] != 1.0 {
		t.Errorf("due: %v", due)
	}
	card := call("GET", "/v1/assets/"+id, "")
	if len(card["service_logs"].([]any)) != 1 {
		t.Errorf("card: %v", card)
	}
}

// Two parents confirm the shared service task at once, each over REST: one
// record and one next term.
func TestTwoParentsCompleteOnceOverREST(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	d := newHub()
	d.auth.tokens = w.IDs
	d.deps.Modules = w.Runner
	h := NewPrivate(d.deps)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", famtest.Args{"type": "car", "name": "Octavia", "space": "family"})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create",
		famtest.Args{"asset": car.ID, "work": "olej", "next_date": "2026-12-30", "every_months": 12})
	plans := func() assets.Plan {
		return famtest.Do[assets.Plans](w, "adam", "maintenance_plan_list", nil).Items[0]
	}
	path := "/v1/todos/" + plans().TodoID + "/complete"

	var wg sync.WaitGroup
	for _, who := range []string{"adam", "bara"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rec := do(h, "POST", path, who, "{}"); rec.Code != http.StatusOK {
				t.Errorf("%s: %d %s", who, rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	logs := famtest.Do[assets.Logs](w, "adam", "service_log_list", famtest.Args{"asset": car.ID}).Items
	if p := plans(); len(logs) != 1 || p.TodoID != "" || p.State.DueOn == nil || p.State.DueOn.String() != "2027-12-30" {
		t.Fatalf("one record, one next term: %d %+v", len(logs), p)
	}
}
