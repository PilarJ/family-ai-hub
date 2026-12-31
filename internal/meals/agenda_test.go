package meals_test

import (
	"strings"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/ops"
)

// Today's meals and what is to be bought are in the one agenda, for those who
// may read them.
func TestAgendaHasTodaysMealsAndShopping(t *testing.T) {
	all := ops.NewCatalog(core.Ops(), lists.Ops(), meals.Ops(), agenda.Ops())
	w := famtest.New(t, all)
	w.SetClock("2026-12-30 16:00")
	famtest.Do[meals.Week](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "title": "Palačinky"})
	famtest.Do[meals.Week](w, "adam", "meal_plan_set", args{"date": "2026-12-31", "meal": "dinner", "title": "Guláš"})
	famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "mouka"}, {"name": "vejce"}}})
	day := famtest.Do[agenda.Day](w, "bara", "agenda_get", nil)
	if len(day.Meals) != 1 || day.Meals[0].Title != "večeře Palačinky" || len(day.Shopping) != 1 || day.Shopping[0].Title != "Nákup – k nakoupení 2" {
		t.Fatalf("%+v %+v", day.Meals, day.Shopping)
	}
	if s := day.Text(); !strings.Contains(s, "Palačinky") || !strings.Contains(s, "k nakoupení 2") {
		t.Fatal(s)
	}
	if got := famtest.Do[agenda.Day](w, "bara", "agenda_get", args{"date": "2026-12-31"}); len(got.Meals) != 1 || len(got.Shopping) != 0 {
		t.Fatalf("tomorrow: %+v %+v", got.Meals, got.Shopping)
	}
	for _, who := range []string{"cizi", "hlas", "panel"} {
		got := famtest.Do[agenda.Day](w, who, "agenda_get", nil)
		if len(got.Meals)+len(got.Shopping) != 0 {
			t.Fatalf("%s: %+v %+v", who, got.Meals, got.Shopping)
		}
	}
	w.Must(w.Runner.SetModule(t.Context(), w.IDs["adam"], domain.ModLists, false))
	if got := famtest.Do[agenda.Day](w, "bara", "agenda_get", nil); len(got.Shopping) != 0 || len(got.Meals) != 1 {
		t.Fatalf("lists off: %+v %+v", got.Meals, got.Shopping)
	}
}
