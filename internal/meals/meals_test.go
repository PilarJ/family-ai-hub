package meals_test

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/ops"
)

var catalog = ops.NewCatalog(core.Ops(), lists.Ops(), meals.Ops())

type args = famtest.Args

func pancakes(w *famtest.World) meals.Recipe {
	w.T.Helper()
	return famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Palačinky", "portions": 2, "ingredients": []args{
		{"text": "200 g mouky", "contains": []string{"lepek"}},
		{"text": "500 ml mléka", "contains": []string{"mléko"}},
		{"text": "2 vejce"},
		{"text": "sůl", "free": true},
	}})
}

func plan(w *famtest.World, who, date, meal, recipe string, portions int) meals.Week {
	w.T.Helper()
	return famtest.Do[meals.Week](w, who, "meal_plan_set", args{"date": date, "meal": meal, "recipe": recipe, "portions": portions})
}

func preview(w *famtest.World) meals.Shopping {
	w.T.Helper()
	return famtest.Do[meals.Shopping](w, "adam", "meal_shopping_preview", args{"date": "2026-12-30"})
}

func export(w *famtest.World, who, token string) lists.Diff {
	w.T.Helper()
	return famtest.Do[lists.Diff](w, who, "meal_shopping_export", args{"date": "2026-12-30", "token": token})
}

func missing(s meals.Shopping) (out []string) {
	for _, l := range s.Missing {
		out = append(out, l.Summary)
	}
	return out
}

func open(w *famtest.World, list string) (out []string) {
	w.T.Helper()
	for _, i := range famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items {
		if i.State == lists.Open {
			out = append(out, i.Summary)
		}
	}
	slices.Sort(out)
	return out
}

func equal(t *testing.T, got []string, want ...string) {
	t.Helper()
	slices.Sort(want)
	got = slices.Sorted(slices.Values(got))
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestPlanStockAndExport(t *testing.T) {
	w := famtest.New(t, catalog)
	r := pancakes(w)
	if r.Visibility != "celá rodina" || r.Ingredients[2].Known || !r.Ingredients[3].Known {
		t.Fatalf("recipe: %+v", r)
	}
	week := plan(w, "adam", "2026-12-30", "dinner", "palačinky", 2)
	if week.Monday.String() != "2026-12-28" || week.ID == "" {
		t.Fatalf("week: %+v", week)
	}
	s := preview(w)
	equal(t, missing(s), "mouky (200 g)", "mléka (500 ml)", "vejce (2 ks)", "sůl")
	if s.ListID != "" {
		t.Error("a preview must not make a list")
	}
	var lists_ int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM shopping_lists`).Scan(&lists_))
	if lists_ != 0 {
		t.Fatal("the preview wrote")
	}

	// Confirmed stock is taken away; an unlike unit is only shown.
	famtest.Do[meals.StockList](w, "adam", "meal_stock_set", args{"name": "mouka", "quantity": 50, "unit": "g"})
	famtest.Do[meals.StockList](w, "bara", "meal_stock_set", args{"name": "sůl"})
	famtest.Do[meals.StockList](w, "adam", "meal_stock_set", args{"name": "mléko", "quantity": 1, "unit": "ks"})
	s = preview(w)
	equal(t, missing(s), "mouky (150 g)", "mléka (500 ml)", "vejce (2 ks)")
	if len(s.Covered) != 1 || !strings.Contains(s.Text(), "Chybí") {
		t.Fatalf("covered: %+v", s)
	}

	d := export(w, "adam", s.Token)
	if len(d.Added) != 3 {
		t.Fatalf("export: %+v", d)
	}
	list := d.ListID
	famtest.Do[lists.Added](w, "bara", "list_item_add", args{"items": []args{{"text": "toaletní papír"}}})

	// The same week again, also by two people at once: nothing doubles.
	token := preview(w).Token
	var wg sync.WaitGroup
	for _, who := range []string{"adam", "bara"} {
		wg.Go(func() {
			if _, err := famtest.Try[lists.Diff](w, who, "meal_shopping_export", args{"date": "2026-12-28", "token": token}); err != nil {
				t.Errorf("%s: %v", who, err)
			}
		})
	}
	wg.Wait()
	equal(t, open(w, list), "mouky (150 g)", "mléka (500 ml)", "vejce (2 ks)", "toaletní papír")

	// Two portions become four: only the difference is offered and written.
	stale := preview(w).Token
	plan(w, "adam", "2026-12-30", "dinner", r.ID, 4)
	w.Refused("adam", "meal_shopping_export", args{"date": "2026-12-30", "token": stale}, domain.ErrVersionConflict)
	s = preview(w)
	equal(t, missing(s), "mouky (350 g)", "mléka (1 l)", "vejce (4 ks)")
	for _, l := range s.Missing {
		if l.Change != "more" {
			t.Errorf("%s: change %q", l.Name, l.Change)
		}
	}
	// Eggs were bought meanwhile: they stay, only the rest is added.
	for _, i := range famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items {
		if i.Title == "vejce" {
			famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{i.ID}})
		}
	}
	s = preview(w)
	d = export(w, "adam", s.Token)
	if len(d.Added) != 1 || d.Added[0].Summary != "vejce (2 ks)" || len(d.Updated) != 2 {
		t.Fatalf("difference: %+v", d)
	}
	equal(t, open(w, list), "mouky (350 g)", "mléka (1000 ml)", "vejce (2 ks)", "toaletní papír")

	// The dish is taken off: its open items go, manual and bought stay.
	famtest.Do[meals.Week](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner"})
	s = preview(w)
	if len(s.Missing) != 0 || len(s.Gone) != 3 {
		t.Fatalf("gone: %+v", s)
	}
	export(w, "adam", s.Token)
	equal(t, open(w, list), "toaletní papír")
}

func TestTwoAtOnceOnOneWeek(t *testing.T) {
	w := famtest.New(t, catalog)
	var wg sync.WaitGroup
	for who, meal := range map[string]string{"adam": "lunch", "bara": "dinner"} {
		wg.Go(func() {
			if _, err := famtest.Try[meals.Week](w, who, "meal_plan_set", args{"date": "2026-12-30", "meal": meal, "title": "Guláš"}); err != nil {
				t.Errorf("%s: %v", who, err)
			}
		})
	}
	wg.Wait()
	week := famtest.Do[meals.Week](w, "adam", "meal_plan_get", args{"only_day": true})
	if len(week.Days) != 1 || len(week.Days[0].Meals) != 2 || week.Days[0].Meals[0].Meal != "lunch" {
		t.Fatalf("week: %+v", week)
	}
	w.Refused("adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "title": "x", "version": 1}, domain.ErrVersionConflict)
	// A dish without a recipe has no ingredients, and says so.
	s := preview(w)
	equal(t, s.Unknown, "Guláš")
}

func TestRestrictionsAudiencesAndRights(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	famtest.Do[meals.Restrictions](w, "adam", "meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}})
	week := plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	e := week.Days[2].Meals[0]
	if len(e.Conflicts) != 1 || !strings.Contains(e.Conflicts[0], "mouky obsahuje lepek") {
		t.Fatalf("conflicts: %+v", e)
	}
	equal(t, e.Unknown, "vejce")

	// A private recipe cannot be named in the family's plan.
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Tajný dort", "portions": 1, "space": "private:adam"})
	w.Refused("adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "recipe": "Tajný dort"}, domain.ErrInvalid)

	// A child reads and changes nothing.
	got := famtest.Do[meals.Week](w, "dite", "meal_plan_get", nil)
	if len(got.Days[2].Meals) != 1 {
		t.Fatalf("child: %+v", got)
	}
	token := preview(w).Token
	w.Refused("dite", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "title": "Pizza"}, domain.ErrForbidden)
	w.Refused("dite", "meal_shopping_export", args{"date": "2026-12-30", "token": token}, domain.ErrForbidden)

	// A stranger sees nothing of the family.
	w.Refused("cizi", "meal_plan_get", args{"space": "family"}, domain.ErrNotFound)
	if r := famtest.Do[meals.Recipes](w, "cizi", "recipe_list", nil); len(r.Items) != 0 {
		t.Fatal("stranger")
	}

	// Panel and voice: only what was published, the restriction never.
	for _, device := range []string{"panel", "hlas"} {
		if got := famtest.Do[meals.Week](w, device, "meal_plan_get", nil); got.ID != "" {
			t.Fatalf("%s before publishing: %+v", device, got)
		}
		w.Publish(device, domain.ModMeals)
		got = famtest.Do[meals.Week](w, device, "meal_plan_get", args{"only_day": true})
		if !strings.Contains(got.Text(), "večeře Palačinky") || strings.Contains(got.Text(), "lepek") || strings.Contains(got.Text(), "Dítě") {
			t.Fatalf("%s: %s", device, got.Text())
		}
		if r := famtest.Do[meals.Restrictions](w, device, "meal_restriction_list", nil); len(r.Items) != 0 {
			t.Fatalf("%s sees restrictions", device)
		}
		w.Refused(device, "meal_shopping_export", args{"date": "2026-12-30", "token": token}, domain.ErrForbidden)
	}

	// A right taken away stops the change.
	_, err := w.Pool.Exec(t.Context(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("bara", "meal_shopping_export", args{"date": "2026-12-30", "token": token, "space": "family"}, domain.ErrNotFound)
	w.Refused("bara", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "title": "x", "space": "family"}, domain.ErrNotFound)
}

// An item the export took back and a person returned is asked for once, also
// when the plan needs it again.
func TestReturnedExportItemIsNotAskedForTwice(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "palačinky", 2)
	list := export(w, "adam", preview(w).Token).ListID
	want := open(w, list)
	famtest.Do[meals.Week](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner"})
	gone := export(w, "adam", preview(w).Token).Removed
	var ids []string
	for _, i := range gone {
		ids = append(ids, i.ID)
	}
	w.Advance(12345 * time.Millisecond)
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"ids": ids})
	equal(t, open(w, list), want...) // what was returned stays
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), want...)
	plan(w, "adam", "2026-12-30", "dinner", "palačinky", 2)
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), want...)
}

// An item a person removed, the plan lowered meanwhile, brought back and bought:
// what is bought counts for the plan, and only the rest of a rise is added.
func TestRemovedExportItemBoughtAfterAllIsCounted(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "palačinky", 4)
	list := export(w, "adam", preview(w).Token).ListID
	var milk string
	for _, i := range famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items {
		if strings.Contains(i.Summary, "mléka") {
			milk = i.ID
		}
	}
	famtest.Do[lists.Changed](w, "adam", "list_item_remove", args{"ids": []string{milk}})
	plan(w, "adam", "2026-12-30", "dinner", "palačinky", 1)
	export(w, "adam", preview(w).Token)
	w.Advance(12345 * time.Millisecond)
	famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk}}) // 1 l
	plan(w, "adam", "2026-12-30", "dinner", "palačinky", 6)
	d := export(w, "adam", preview(w).Token)
	var added []string
	for _, i := range d.Added {
		if strings.Contains(i.Summary, "mléka") {
			added = append(added, i.Summary)
		}
	}
	equal(t, added, "mléka (0,5 l)") // 1,5 l needed, 1 l bought
}
