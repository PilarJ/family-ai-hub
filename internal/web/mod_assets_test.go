package web

import (
	"html"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/famtest"
)

func init() {
	for _, path := range []string{"/assets", "/assets/{id}", "/assets/{id}/service", "/assets/{id}/readings", "/assets/{id}/plans",
		"/assets/{id}/expiries", "/service/{id}", "/plans/{id}"} {
		unconfirmed[path] = "content"
	}
}

func TestAssetPages(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/assets", "type", "car", "name", "Modrá Octavia", "space", "family", "plate", "1AB 2345", "request_id", "w1"), http.StatusSeeOther)
	car := famtest.Do[assets.List](w, "adam", "asset_list", nil).Items[0]
	page := "/assets/" + car.ID

	to := a.post("adam", page+"/service", "work", "výměna stěračů", "done_on", "2026-12-29", "amount", "350,50", "currency", "CZK", "odometer", "1000")
	a.status(to, http.StatusSeeOther)
	log := to.Header().Get("Location")
	a.status(a.post("adam", page+"/plans", "work", "olej", "next_date", "2026-12-30", "every_months", "12"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/readings", "metric", "km", "value", "1500"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2027-01-10"), http.StatusSeeOther)

	body := a.status(a.get("adam", page), http.StatusOK)
	for _, want := range []string{"1AB 2345", "výměna stěračů", "350.5 CZK", "1500 km", "STK", "olej"} {
		if !strings.Contains(body, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	log = strings.TrimSuffix(log, "?msg=saved")
	body = a.status(a.get("adam", log), http.StatusOK)
	if !strings.Contains(body, "Propojit a splnit") {
		t.Error("the open task of the plan is not offered")
	}
	a.status(a.post("adam", log, "work", "výměna předních stěračů", "done_on", "2026-12-29", "version", "1"), http.StatusSeeOther)
	if body = a.status(a.get("adam", log), http.StatusOK); !strings.Contains(body, "Dřívější hodnoty") {
		t.Error("no history of the correction")
	}
	plan := famtest.Do[assets.Plans](w, "adam", "maintenance_plan_list", nil).Items[0]
	a.status(a.get("adam", "/plans/"+plan.ID), http.StatusOK)
	a.status(a.post("adam", "/plans/"+plan.ID, "work", "olej a filtr", "active", "1", "was_every_months", "12", "every_months", "24",
		"was_next_date", "2026-12-30", "next_date", "2026-12-30"), http.StatusSeeOther)
	if got := famtest.Do[assets.Plans](w, "adam", "maintenance_plan_list", nil).Items[0]; got.Rule.EveryMonths != 24 || got.Work != "olej a filtr" {
		t.Errorf("plan: %+v", got)
	}

	if body = a.status(a.get("adam", "/today"), http.StatusOK); !strings.Contains(body, "STK") {
		t.Error("nothing on the first page")
	}
	a.status(a.get("cizi", page), http.StatusNotFound)
	a.status(a.post("dite", page+"/service", "work", "x"), http.StatusForbidden)
	if body = a.status(a.get("dite", page), http.StatusOK); strings.Contains(body, "Zapsat servis") {
		t.Error("a child is offered to write")
	}
}

// Two parents press "done" on the shared service task at once.
func TestTwoParentsCompleteOnceOnTheWeb(t *testing.T) {
	a, w := moduleApp(t)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", famtest.Args{"type": "car", "name": "Octavia", "space": "family"})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create",
		famtest.Args{"asset": car.ID, "work": "olej", "next_date": "2026-12-30", "every_months": 12})
	plan := func() assets.Plan {
		return famtest.Do[assets.Plans](w, "adam", "maintenance_plan_list", nil).Items[0]
	}
	path := "/todos/" + plan().TodoID + "/complete"

	var wg sync.WaitGroup
	for _, who := range []string{"adam", "bara"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res := a.post(who, path); res.Code != http.StatusSeeOther {
				t.Errorf("%s: %d", who, res.Code)
			}
		}()
	}
	wg.Wait()
	logs := famtest.Do[assets.Logs](w, "adam", "service_log_list", famtest.Args{"asset": car.ID}).Items
	if p := plan(); len(logs) != 1 || p.TodoID != "" || p.State.DueOn == nil || p.State.DueOn.String() != "2027-12-30" {
		t.Fatalf("one record, one next term: %d %+v", len(logs), p)
	}
}

func TestAssetExpiryReminderPrefill(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/assets", "type", "car", "name", "Modrá Octavia", "space", "family", "request_id", "w1"), http.StatusSeeOther)
	car := famtest.Do[assets.List](w, "adam", "asset_list", nil).Items[0]
	page := "/assets/" + car.ID
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2027-01-10"), http.StatusSeeOther)

	link := regexp.MustCompile(`href="(/todos/new\?[^"]+)"`).FindStringSubmatch(a.status(a.get("adam", page), http.StatusOK))
	if link == nil {
		t.Fatal("no reminder link")
	}
	before := taskCount(w)
	form := a.status(a.get("adam", html.UnescapeString(link[1])), http.StatusOK)
	has(t, form, `value="STK: Modrá Octavia"`, `value="2027-01-10"`, `value="family" selected`, `name="about" value="`+car.ID+`"`)
	if taskCount(w) != before {
		t.Fatal("opening the form made a task")
	}
	path := created(t, a, "adam", "key", "s1", "title", "STK: Modrá Octavia", "date", "2027-01-10", "space", "family", "about", car.ID)
	has(t, a.status(a.get("adam", path), http.StatusOK), "Týká se", "Modrá Octavia")
}

// A page from before a renewal does not take the renewed date away.
func TestOldPageKeepsARenewedExpiry(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/assets", "type", "car", "name", "Modrá Octavia", "space", "family", "request_id", "w1"), http.StatusSeeOther)
	page := "/assets/" + famtest.Do[assets.List](w, "adam", "asset_list", nil).Items[0].ID
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2027-01-10"), http.StatusSeeOther)
	shown := `name="valid_to" value="2027-01-10"><input type="hidden" name="remove"`
	has(t, a.status(a.get("adam", page), http.StatusOK), shown)
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2029-01-10"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2027-01-10", "remove", "1"), http.StatusConflict)
	has(t, a.status(a.get("adam", page), http.StatusOK), `value="2029-01-10"`)
	a.status(a.post("adam", page+"/expiries", "kind", "stk", "valid_to", "2029-01-10", "remove", "1"), http.StatusSeeOther)
	has(t, a.status(a.get("adam", page), http.StatusOK), "Nic uloženého.")
}
