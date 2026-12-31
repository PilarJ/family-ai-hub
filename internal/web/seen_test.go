package web

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/inventory"
	"familyhub/internal/lists"
	"familyhub/internal/notify"
	"familyhub/internal/pets"
)

// A button for "the last", "all" or "today" means what the page showed, not
// what the server would choose when it arrives.

func TestLateBatchUndoDoesNotReturnAnOlderBatch(t *testing.T) {
	a, w := moduleApp(t)
	to := a.post("adam", "/lists", "name", "Nákup", "space", "family", "key", "k1")
	a.status(to, http.StatusSeeOther)
	page := strings.Split(to.Header().Get("Location"), "?")[0]
	a.status(a.post("adam", page+"/add", "text", "mléko, chléb", "key", "k2"), http.StatusSeeOther)
	get := func() map[string]string {
		out := map[string]string{}
		for _, i := range famtest.Do[lists.List](w, "adam", "list_get", famtest.Args{"id": strings.TrimPrefix(page, "/lists/")}).Items {
			out[i.Summary] = i.State
		}
		return out
	}
	show := func() string { return a.status(a.get("adam", page), http.StatusOK) }
	for i, it := range famtest.Do[lists.List](w, "adam", "list_get", famtest.Args{"id": strings.TrimPrefix(page, "/lists/")}).Items {
		w.SetClock([]string{"2026-12-30 18:00", "2026-12-30 18:30"}[i])
		a.status(a.post("adam", page+"/check", sent(t, show(), page+"/check", it.ID)...), http.StatusSeeOther)
	}
	w.SetClock("2026-12-30 19:01")
	mine, theirs := sent(t, show(), page+"/undo", ""), sent(t, show(), page+"/undo", "")
	a.status(a.post("adam", page+"/undo", mine...), http.StatusSeeOther)
	before := get()
	body := a.status(a.post("adam", page+"/undo", theirs...), http.StatusConflict)
	after := get()
	if before["mléko"] != after["mléko"] || before["chléb"] != after["chléb"] || !strings.Contains(body, "mléko") {
		t.Errorf("%v -> %v", before, after)
	}
}

func TestReadAllMarksOnlyWhatWasShown(t *testing.T) {
	a, w := moduleApp(t)
	created(t, a, "adam", "title", "Vzít léky", "date", "2026-12-30", "time", "19:15", "space", "private:adam")
	created(t, a, "adam", "title", "Zamknout", "date", "2026-12-30", "time", "19:30", "space", "private:adam")
	tick := func(at string) {
		w.SetClock(at)
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
	}
	tick("2026-12-30 19:15")
	form := sent(t, a.status(a.get("adam", "/notices"), http.StatusOK), "/notices/confirm", "")
	tick("2026-12-30 19:30")
	a.status(a.post("adam", "/notices/confirm", form...), http.StatusSeeOther)
	a.status(a.post("adam", "/notices/confirm", form...), http.StatusSeeOther)
	var open []string
	for _, n := range famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items {
		open = append(open, n.Title)
	}
	if !slices.Equal(open, []string{"Zamknout"}) {
		t.Errorf("still to read: %v", open)
	}
}

func TestYesterdaysCareButtonDoesNotWriteToday(t *testing.T) {
	a, w := moduleApp(t)
	p := famtest.Do[pets.Card](w, "adam", "pet_create", famtest.Args{"name": "Rex", "species": "pes"})
	w.SetClock("2026-12-30 23:50")
	card := a.status(a.get("adam", "/pets/"+p.ID), http.StatusOK)
	dinner := sent(t, card, "/pets/"+p.ID+"/log", "evening")
	w.SetClock("2026-12-31 07:00")
	body := a.status(a.post("adam", "/pets/"+p.ID+"/log", dinner...), http.StatusConflict)
	if !strings.Contains(body, "jiného dne") || !strings.Contains(body, "Večeře") {
		t.Error(body)
	}
	status := famtest.Do[pets.Status](w, "adam", "pet_status", famtest.Args{"pet": "Rex"})
	if !strings.Contains(status.Text(), "nevím") {
		t.Error(status.Text())
	}
	card = a.status(a.get("adam", "/pets/"+p.ID), http.StatusOK)
	a.status(a.post("adam", "/pets/"+p.ID+"/log", sent(t, card, "/pets/"+p.ID+"/log", "evening")...), http.StatusSeeOther)
}

func TestOldReturnButtonDoesNotEndTheNextLoan(t *testing.T) {
	a, w := moduleApp(t)
	add := func(name, typ, in string) string {
		x := famtest.Args{"type": typ, "name": name}
		if in == "" {
			x["space"] = "family"
		} else {
			x["in"] = in
		}
		return famtest.Do[inventory.Saved](w, "adam", "inventory_create", x).Item.ID
	}
	drill := add("Vrtačka", "thing", add("Garáž", "room", add("Dům", "house", "")))
	page := "/inventory/" + drill
	show := func() string { return a.status(a.get("adam", page), http.StatusOK) }
	famtest.Do[inventory.Saved](w, "adam", "inventory_lend", famtest.Args{"item": drill, "to": "Teta"})
	old := sent(t, show(), page+"/return", "")
	famtest.Do[inventory.Saved](w, "adam", "inventory_return", famtest.Args{"item": drill})
	famtest.Do[inventory.Saved](w, "adam", "inventory_lend", famtest.Args{"item": drill, "to": "Soused"})
	body := a.status(a.post("adam", page+"/return", old...), http.StatusConflict)
	card := famtest.Do[inventory.Card](w, "adam", "inventory_get", famtest.Args{"id": drill})
	if card.LentOn == nil || card.LentTo != "Soused" {
		t.Errorf("the new loan ended: %+v %s", card, body)
	}
	a.status(a.post("adam", page+"/return", sent(t, show(), page+"/return", "")...), http.StatusSeeOther)
}
