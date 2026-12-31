package web

import (
	"net/http"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/pets"
)

func init() {
	for _, p := range []string{"/pets", "/pets/{id}", "/pets/{id}/log", "/pets/{id}/plans", "/pets/{id}/terms", "/pets/{id}/stock",
		"/pets/records/{id}/remove", "/pets/plans/{id}/remove"} {
		unconfirmed[p] = "content"
	}
}

func TestPetsWeb(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/pets", "name", "Rex <b>", "species", "pes", "request_id", "p1"), http.StatusSeeOther)
	pet := famtest.Do[pets.List](w, "adam", "pet_list", nil).Items[0]
	page := "/pets/" + pet.ID

	body := a.status(a.get("dite", page), http.StatusOK)
	for _, want := range []string{"Rex &lt;b&gt;", "Večeře", "Porce navíc"} {
		if !strings.Contains(body, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	if strings.Contains(body, "Upravit kartu") {
		t.Error("a child may not edit the card")
	}
	to := a.post("dite", page+"/log", "type", "feeding", "part", "evening", "request_id", "l1")
	a.status(to, http.StatusSeeOther)
	to = a.post("adam", page+"/log", "type", "feeding", "part", "evening", "request_id", "l2")
	if loc := to.Header().Get("Location"); !strings.Contains(loc, "pet_existing") {
		t.Errorf("second confirmation: %s", loc)
	}
	a.status(a.post("adam", page+"/plans", "type", "walk", "part", "noon", "freq", "daily", "request_id", "pl1"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/terms", "label", "vzteklina", "date", "2027-01-10", "remind_days", "7", "request_id", "t1"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/stock", "name", "granule", "quantity", "0,5", "unit", "kg", "low_at", "1", "request_id", "s1"), http.StatusSeeOther)
	card := famtest.Do[pets.Card](w, "adam", "pet_get", famtest.Args{"id": pet.ID})
	body = a.status(a.get("adam", page), http.StatusOK)
	for _, want := range []string{"ano – Dítě", "vzteklina: 10. 1. 2027", "potvrzeno: Adam", "dochází", "dostanou rodiče upozornění", "Zrušit", "venčení v poledne"} {
		if !strings.Contains(body, want) {
			t.Errorf("card lacks %q", want)
		}
	}
	today := a.status(a.get("adam", "/today"), http.StatusOK)
	if !strings.Contains(today, "večeře") || !strings.Contains(today, page+"/log") {
		t.Error("today card")
	}
	a.status(a.post("adam", "/pets/records/"+card.Logs[0].ID+"/remove", "pet", pet.ID), http.StatusSeeOther)
	a.status(a.post("adam", "/pets/plans/"+card.Plans[0].ID+"/remove", "pet", pet.ID), http.StatusSeeOther)
	a.status(a.post("adam", page, "version", "1", "name", "Rex"), http.StatusConflict)
	to = a.get("adam", "/pets/record/"+card.Plans[0].ID)
	a.status(to, http.StatusSeeOther)
	a.status(a.post("adam", "/pets", "name", "Micka", "species", "kočka", "request_id", "p2"), http.StatusSeeOther)
	for _, p := range famtest.Do[pets.List](w, "adam", "pet_list", nil).Items {
		body = a.status(a.get("adam", "/pets/"+p.ID), http.StatusOK)
		if walk := strings.Contains(body, "Venčení ráno"); walk != (p.Species == "pes") {
			t.Errorf("%s: walk buttons %v", p.Species, walk)
		}
	}
	a.status(a.get("cizi", page), http.StatusNotFound)
	a.status(a.post("cizi", page+"/log", "type", "walk"), http.StatusNotFound)
	a.status(a.post("dite", page+"/stock", "name", "x", "quantity", "1"), http.StatusForbidden)
	if err := w.Runner.SetModule(t.Context(), w.IDs["adam"], domain.ModPets, false); err != nil {
		t.Fatal(err)
	}
	a.status(a.get("adam", page), http.StatusNotFound)
}

// A page from before a new date does not take the new date away.
func TestOldPageKeepsANewPetTerm(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/pets", "name", "Roxy", "species", "pes", "request_id", "p1"), http.StatusSeeOther)
	page := "/pets/" + famtest.Do[pets.List](w, "adam", "pet_list", nil).Items[0].ID
	set := func(want int, kv ...string) {
		t.Helper()
		a.status(a.post("adam", page+"/terms", append([]string{"label", "vzteklina"}, kv...)...), want)
	}
	set(http.StatusSeeOther, "date", "2027-01-10", "remind_days", "7", "request_id", "t1")
	has(t, a.status(a.get("adam", page), http.StatusOK), `name="date" value="2027-01-10"><input type="hidden" name="remove"`)
	set(http.StatusSeeOther, "date", "2028-01-10", "remind_days", "7", "request_id", "t2")
	set(http.StatusConflict, "date", "2027-01-10", "remove", "1", "request_id", "t3")
	has(t, a.status(a.get("adam", page), http.StatusOK), `value="2028-01-10"`)
	set(http.StatusSeeOther, "date", "2028-01-10", "remove", "1", "request_id", "t4")
	has(t, a.status(a.get("adam", page), http.StatusOK), "Žádný potvrzený termín.")
}
