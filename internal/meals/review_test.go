package meals_test

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
)

type obj = map[string]any

func shopping(w *famtest.World, who string, a args) obj {
	w.T.Helper()
	a["date"] = "2026-12-30"
	return famtest.Do[obj](w, who, "meal_shopping_preview", a)
}

func privatePlan(w *famtest.World) {
	w.T.Helper()
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Tajný dort", "portions": 1, "space": "private:adam",
		"ingredients": []args{{"text": "2 vejce"}}})
	famtest.Do[obj](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "recipe": "Tajný dort", "space": "private:adam"})
}

// D1: a week never reaches another space by default.
func TestExportStaysInTheSpaceOfTheWeek(t *testing.T) {
	w := famtest.New(t, catalog)
	family := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"text": "papír"}}}).ListID
	privatePlan(w)

	s := shopping(w, "adam", args{"space": "private:adam"})
	if s["list_id"] != nil {
		t.Fatalf("a private week got a shared default: %v", s)
	}
	w.Refused("adam", "meal_shopping_export", args{"date": "2026-12-30", "space": "private:adam", "token": s["token"]}, domain.ErrInvalid)
	equal(t, open(w, family), "papír")

	// Named explicitly: the preview says who will see it, and only then it goes.
	s = shopping(w, "adam", args{"space": "private:adam", "list": family})
	if s["list_visibility"] != "celá rodina" {
		t.Fatalf("audience: %v", s)
	}
	famtest.Do[obj](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "space": "private:adam", "list": family, "token": s["token"]})
	equal(t, open(w, family), "papír", "vejce (2 ks)")
	// Naming it once does not make it the default.
	if s = shopping(w, "adam", args{"space": "private:adam"}); s["list_id"] != nil {
		t.Fatalf("default crossed over: %v", s)
	}
}

// D1: a private list leaves no trace in a shared week.
func TestPrivateListStaysOutOfASharedWeek(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	mine := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Moje"}).ID
	s := shopping(w, "adam", args{"list": mine})
	famtest.Do[obj](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "list": mine, "token": s["token"]})

	var n int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM meal_weeks WHERE list_id::text=$1)
		+ (SELECT count(*) FROM object_events e JOIN meal_weeks m ON m.object_id=e.object_id WHERE e.detail::text LIKE '%'||$1||'%')`, mine).Scan(&n))
	if n != 0 {
		t.Fatalf("the private list is in the shared week %d times", n)
	}
	famtest.Do[obj](w, "bara", "meal_shopping_preview", args{"date": "2026-12-30"})
}

// D2: the plan works without the shopping lists, and they are not reached around.
func TestListsOffOrTakenAway(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	list := export(w, "adam", preview(w).Token).ListID
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 4)
	token := preview(w).Token

	check := func() {
		t.Helper()
		s := shopping(w, "adam", args{})
		if s["list_id"] != nil || len(s["gone"].([]any)) != 0 || len(s["missing"].([]any)) == 0 {
			t.Fatalf("the preview reached the lists: %v", s)
		}
		w.Refused("adam", "meal_shopping_preview", args{"date": "2026-12-30", "list": list}, domain.ErrForbidden)
		w.Refused("adam", "meal_shopping_export", args{"date": "2026-12-30", "list": list, "token": token}, domain.ErrForbidden)
		w.Refused("adam", "meal_shopping_export", args{"date": "2026-12-30", "token": s["token"]}, domain.ErrForbidden)
		plan(w, "adam", "2026-12-30", "lunch", "Palačinky", 1)
	}
	_, err := w.Pool.Exec(t.Context(), `UPDATE settings SET value = value || '{"lists":false}' WHERE key='modules'`)
	w.Must(err)
	check()
	_, err = w.Pool.Exec(t.Context(), `UPDATE settings SET value = value || '{"lists":true}' WHERE key='modules'`)
	w.Must(err)
	_, err = w.Pool.Exec(t.Context(), `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["adam"].Principal.ID,
		[]string{"meal_shopping_preview", "meal_shopping_export", "meal_plan_set", "meal_plan_get"})
	w.Must(err)
	check()
}

// D2: without the right to the restrictions their details are not told.
func TestRestrictionDetailsNeedTheRight(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	famtest.Do[obj](w, "adam", "meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}})
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	_, err := w.Pool.Exec(t.Context(), `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, []string{"meal_plan_get"})
	w.Must(err)
	week := famtest.Do[meals.Week](w, "bara", "meal_plan_get", nil)
	if e := week.Days[2].Meals[0]; len(e.Conflicts) != 0 || !week.Unchecked || !strings.Contains(week.Text(), "nejsou zohledněná") {
		t.Fatalf("told %v, unchecked %v", e.Conflicts, week.Unchecked)
	}
	if famtest.Do[meals.Week](w, "adam", "meal_plan_get", nil).Unchecked {
		t.Error("Adam may read them")
	}
}

// D3: a stored answer that quotes a restriction needs it readable still.
func TestRepeatedAnswerChecksRestrictions(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[obj](w, "adam", "meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}})
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Chléb", "portions": 1, "space": "private:adam",
		"ingredients": []args{{"text": "mouka", "contains": []string{"lepek"}}}})
	in := args{"date": "2026-12-30", "meal": "dinner", "recipe": "Chléb", "space": "private:adam", "request_id": "r"}
	if e := famtest.Do[meals.Week](w, "adam", "meal_plan_set", in).Days[2].Meals[0]; len(e.Conflicts) != 1 {
		t.Fatalf("conflicts: %+v", e)
	}
	_, err := w.Pool.Exec(t.Context(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["adam"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("adam", "meal_plan_set", in, domain.ErrNotFound)
}

func check(w *famtest.World, list, title string) {
	w.T.Helper()
	for _, i := range famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items {
		if i.Title == title && i.State == lists.Open {
			famtest.Do[obj](w, "adam", "list_item_check", args{"ids": []string{i.ID}})
		}
	}
}

// D4: what was bought and then confirmed as stock is taken away only once.
func TestBoughtThenStockedCountsOnce(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Vejce", "portions": 2,
		"ingredients": []args{{"text": "2 vejce"}, {"text": "sůl"}}})
	plan(w, "adam", "2026-12-30", "dinner", "Vejce", 2)
	list := export(w, "adam", preview(w).Token).ListID
	check(w, list, "vejce")
	check(w, list, "sůl")
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 2})
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "sůl"})
	equal(t, missing(preview(w)))

	plan(w, "adam", "2026-12-30", "dinner", "Vejce", 4)
	s := preview(w)
	equal(t, missing(s), "vejce (2 ks)")
	export(w, "adam", s.Token)
	equal(t, open(w, list), "vejce (2 ks)")

	// Bought again but not confirmed: only what is beyond both is added.
	check(w, list, "vejce")
	plan(w, "adam", "2026-12-30", "dinner", "Vejce", 6)
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), "vejce (2 ks)")

	// The salt ran out: it is asked for again.
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "sůl", "remove": true})
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), "sůl", "vejce (2 ks)")
}

// D5: the confirmation is of the difference shown.
func TestTokenCoversTheShownDifference(t *testing.T) {
	for name, meanwhile := range map[string]func(w *famtest.World, it lists.Item){
		"bought": func(w *famtest.World, it lists.Item) {
			famtest.Do[obj](w, "bara", "list_item_check", args{"ids": []string{it.ID}})
		},
		"edited": func(w *famtest.World, it lists.Item) {
			famtest.Do[obj](w, "bara", "list_item_update", args{"id": it.ID, "version": it.Version, "quantity": 7})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Vejce", "portions": 2, "ingredients": []args{{"text": "2 vejce"}}})
			plan(w, "adam", "2026-12-30", "dinner", "Vejce", 2)
			list := export(w, "adam", preview(w).Token).ListID
			plan(w, "adam", "2026-12-30", "dinner", "Vejce", 4)
			token := preview(w).Token
			meanwhile(w, famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items[0])
			w.Refused("adam", "meal_shopping_export", args{"date": "2026-12-30", "token": token}, domain.ErrVersionConflict)
		})
	}
}

// D6: version 0 says the week must not exist yet.
func TestVersionZeroMeansNewWeek(t *testing.T) {
	w := famtest.New(t, catalog)
	in := args{"date": "2026-12-30", "meal": "dinner", "title": "Guláš", "version": 0}
	famtest.Do[obj](w, "adam", "meal_plan_set", in)
	in["title"] = "Rizoto"
	w.Refused("bara", "meal_plan_set", in, domain.ErrVersionConflict)
	delete(in, "version")
	famtest.Do[obj](w, "bara", "meal_plan_set", in)
}

// D7: an unknown composition is told also when nobody entered a restriction.
func TestUnknownWithoutRestrictions(t *testing.T) {
	w := famtest.New(t, catalog)
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	famtest.Do[obj](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "title": "Guláš"})
	got := famtest.Do[meals.Week](w, "adam", "meal_plan_get", nil).Days[2].Meals
	equal(t, got[0].Unknown, "Guláš")
	equal(t, got[1].Unknown, "vejce")
}

// D19: a write names the changed record.
func TestWritesNameTheRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	named := func(what string, v any) obj {
		t.Helper()
		o, _ := v.(obj)
		if o["id"] == nil || o["version"] == nil || o["visibility"] == nil {
			t.Fatalf("%s: %v", what, v)
		}
		return o
	}
	named("plan", famtest.Do[obj](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "title": "Guláš"}))
	for _, c := range []struct {
		op      string
		set, rm args
	}{
		{"meal_stock_set", args{"name": "rýže"}, args{"name": "rýže", "remove": true}},
		{"meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}}, args{"who": "Dítě"}},
	} {
		made := named(c.op, famtest.Do[obj](w, "adam", c.op, c.set)["changed"])
		c.rm["request_id"] = "rm-" + c.op
		gone := named(c.op+" removal", famtest.Do[obj](w, "adam", c.op, c.rm)["changed"])
		again := named(c.op+" repeated", famtest.Do[obj](w, "adam", c.op, c.rm)["changed"])
		if gone["id"] != made["id"] || gone["removed"] != true || again["id"] != made["id"] {
			t.Fatalf("%s: %v %v %v", c.op, made, gone, again)
		}
	}
	famtest.Do[obj](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "lunch", "title": "Vejce"})
	pancakes(w)
	plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
	named("export", famtest.Do[obj](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "token": preview(w).Token})["week"])
}
