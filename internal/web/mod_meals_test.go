package web

import (
	"html"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/meals"
)

func init() {
	for _, p := range []string{"/meals/plan", "/meals/shopping", "/meals/recipes/{$}", "/meals/recipes/{id}", "/meals/stock", "/meals/restrictions"} {
		unconfirmed[p] = "content of the meal plan"
	}
}

func TestMealsWeb(t *testing.T) {
	a, w := moduleApp(t)
	to := a.post("adam", "/meals/recipes/", "name", "Palačinky <b>", "space", "family", "portions", "2",
		"ingredients", "200 g mouky | lepek\r\n2 vejce\r\nsůl | -", "steps", "smíchat", "key", "r1")
	a.status(to, http.StatusSeeOther)
	recipe := strings.TrimSuffix(to.Header().Get("Location"), "?msg=saved")
	rid := strings.TrimPrefix(recipe, "/meals/recipes/")
	body := a.status(a.get("adam", recipe), http.StatusOK)
	for _, want := range []string{"mouky (200 g)", "složení neznámé", "200 g mouky | lepek", "sůl | -", "Palačinky &lt;b&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("recipe page lacks %q", want)
		}
	}
	got := famtest.Do[meals.Recipe](w, "adam", "recipe_get", famtest.Args{"id": rid})
	if len(got.Ingredients) != 3 || got.Ingredients[1].Known {
		t.Fatalf("ingredients: %+v", got.Ingredients)
	}

	has(t, body, "Když surovina nic z toho neobsahuje, napište pomlčku")
	a.status(a.post("adam", "/meals/restrictions", "who", "Dítě", "avoid", "lepek", "space", "family"), http.StatusSeeOther)
	a.status(a.post("adam", "/meals/plan", "date", "2026-12-30", "space", "family", "meal", "dinner", "recipe", rid, "portions", "4"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/meals?date=2026-12-30"), http.StatusOK)
	for _, want := range []string{"Pozor: Dítě: mouky obsahuje lepek", "Složení neznámé: vejce", "/meals/shopping?date=2026-12-28"} {
		if !strings.Contains(body, want) {
			t.Errorf("week lacks %q", want)
		}
	}
	if body = a.status(a.get("dite", "/meals"), http.StatusOK); strings.Contains(body, `action="/meals/plan"`) {
		t.Error("a child has nothing to change")
	}
	if today := a.status(a.get("adam", "/today"), http.StatusOK); !strings.Contains(today, "Jídlo dnes") || !strings.Contains(today, "Palačinky") {
		t.Error("today card")
	}

	a.status(a.post("adam", "/meals/stock", "name", "mouka", "quantity", "100", "unit", "g", "space", "family"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/meals/shopping?date=2026-12-30&space=family"), http.StatusOK)
	for _, want := range []string{"mouky (300 g)", "doma 100 g", "vejce (4 ks)", "Potvrdit a zapsat"} {
		if !strings.Contains(body, want) {
			t.Errorf("preview lacks %q", want)
		}
	}
	token := regexp.MustCompile(`name="token" value="([0-9a-f]+)"`).FindStringSubmatch(body)[1]
	done := a.post("adam", "/meals/shopping", "date", "2026-12-30", "space", "family", "token", token)
	a.status(done, http.StatusSeeOther)
	if !regexp.MustCompile(`^/lists/[0-9a-f-]{36}\?msg=saved$`).MatchString(done.Header().Get("Location")) {
		t.Fatal("redirected to", done.Header().Get("Location"))
	}
	if body = a.status(a.get("adam", strings.TrimSuffix(done.Header().Get("Location"), "?msg=saved")), http.StatusOK); !strings.Contains(body, "mouky (300 g)") {
		t.Error("list")
	}
	a.status(a.post("adam", "/meals/shopping", "date", "2026-12-30", "space", "family", "token", "wrong"), http.StatusConflict)
	a.status(a.post("dite", "/meals/plan", "date", "2026-12-30", "space", "family", "meal", "lunch", "title", "x"), http.StatusForbidden)
	a.status(a.get("cizi", recipe), http.StatusNotFound)
	// A week changed meanwhile is not overwritten from an old page.
	a.status(a.post("adam", "/meals/plan", "date", "2026-12-30", "space", "family", "meal", "dinner", "title", "Polévka", "version", "99"), http.StatusConflict)
	a.status(a.get("adam", "/meals/settings"), http.StatusOK)
	a.status(a.get("adam", "/meals/recipes/"), http.StatusOK)
	a.status(a.post("adam", recipe, "version", "1", "archived", "1"), http.StatusSeeOther)
}

// D6: two forms of one empty week do not overwrite each other. D8: editing the
// steps leaves the ingredients as they were.
func TestMealsWebKeeps(t *testing.T) {
	a, w := moduleApp(t)
	form := []string{"date", "2026-12-30", "space", "family", "meal", "dinner", "version", "0"}
	a.status(a.post("adam", "/meals/plan", append(form, "title", "Guláš")...), http.StatusSeeOther)
	a.status(a.post("bara", "/meals/plan", append(form, "title", "Rizoto")...), http.StatusConflict)

	made := famtest.Do[meals.Recipe](w, "adam", "recipe_create", famtest.Args{"name": "Salát", "portions": 2, "ingredients": []famtest.Args{
		{"name": "olej", "quantity": 2, "unit": "lžíce"},
		{"name": "2 druhy sýra", "contains": []string{"mléko"}},
		{"name": "ocet", "quantity": 1, "unit": "lžíce", "free": true},
	}})
	path := "/meals/recipes/" + made.ID
	body := a.status(a.get("adam", path), http.StatusOK)
	lines := html.UnescapeString(regexp.MustCompile(`(?s)<textarea name="ingredients"[^>]*>(.*?)</textarea>`).FindStringSubmatch(body)[1])
	a.status(a.post("adam", path, "version", "1", "name", "Salát", "portions", "2", "steps", "zamíchat",
		"ingredients", strings.ReplaceAll(lines, "\n", "\r\n")), http.StatusSeeOther)
	got := famtest.Do[meals.Recipe](w, "adam", "recipe_get", famtest.Args{"id": made.ID})
	if !reflect.DeepEqual(got.Ingredients, made.Ingredients) {
		t.Fatalf("changed:\n%+v\n%+v", made.Ingredients, got.Ingredients)
	}
	// Only the amount or the composition is rewritten: name and unit stay.
	lines = strings.Replace(lines, "2 lžíce olej", "3 lžíce olej | sezam", 1)
	a.status(a.post("adam", path, "version", "2", "name", "Salát", "portions", "2", "ingredients", lines), http.StatusSeeOther)
	oil := famtest.Do[meals.Recipe](w, "adam", "recipe_get", famtest.Args{"id": made.ID}).Ingredients[0]
	if oil.Name != "olej" || oil.Unit != "lžíce" || *oil.Quantity != 3 || len(oil.Contains) != 1 {
		t.Fatalf("oil: %+v", oil)
	}
}

// D8: an ingredient whose name begins with the separator survives a save.
func TestMealsWebKeepsAWholeLine(t *testing.T) {
	a, w := moduleApp(t)
	made := famtest.Do[meals.Recipe](w, "adam", "recipe_create", famtest.Args{"name": "Směs", "portions": 1, "ingredients": []famtest.Args{
		{"name": "| arašídy"}, {"name": "| sezam", "contains": []string{"sezam"}},
	}})
	path := "/meals/recipes/" + made.ID
	body := a.status(a.get("adam", path), http.StatusOK)
	lines := html.UnescapeString(regexp.MustCompile(`(?s)<textarea name="ingredients"[^>]*>(.*?)</textarea>`).FindStringSubmatch(body)[1])
	a.status(a.post("adam", path, "version", "1", "name", "Směs", "portions", "1", "steps", "nasypat", "ingredients", lines), http.StatusSeeOther)
	got := famtest.Do[meals.Recipe](w, "adam", "recipe_get", famtest.Args{"id": made.ID})
	if !reflect.DeepEqual(got.Ingredients, made.Ingredients) {
		t.Fatalf("changed:\n%+v\n%+v", made.Ingredients, got.Ingredients)
	}
}
