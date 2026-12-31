package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"familyhub/internal/digest"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/modules"
)

// The acceptance scenario of the meal plan: recipe, week, preview, confirmation,
// shopping list, and the change from two to four portions.
func TestMealsToShoppingREST(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	auth := &fakeAuth{tokens: map[string]*domain.Identity{}}
	for name, id := range w.IDs {
		cp := *id
		cp.ConnectionKind = domain.ConnPAT
		auth.tokens[name] = &cp
	}
	h := NewPrivate(Deps{Auth: auth, Modules: w.Runner, Audience: domain.AudiencePrivate, BaseURL: base})
	call := func(who, method, path, body string, status int, out any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, request(method, path, who, body))
		if rec.Code != status {
			t.Fatalf("%s %s as %s: %d %s", method, path, who, rec.Code, rec.Body)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var recipe meals.Recipe
	call("adam", "POST", "/v1/recipes", `{"name":"Rizoto","portions":2,"ingredients":[{"text":"150 g rýže","free":true},{"text":"1 cibule"}],"request_id":"r"}`, 201, &recipe)
	set := func(portions string) {
		call("adam", "PUT", "/v1/meal-plan", `{"date":"2026-12-31","meal":"dinner","recipe":"`+recipe.ID+`","portions":`+portions+`}`, 200, nil)
	}
	set("2")
	var preview meals.Shopping
	call("adam", "GET", "/v1/meal-shopping?date=2026-12-31", "", 200, &preview)
	var diff lists.Diff
	export := `{"date":"2026-12-31","token":"` + preview.Token + `","request_id":"e1"}`
	call("adam", "POST", "/v1/meal-shopping", export, 200, &diff)
	call("adam", "POST", "/v1/meal-shopping", export, 200, nil) // the same request again
	list := diff.ListID
	call("adam", "GET", "/v1/meal-shopping?date=2026-12-31", "", 200, &preview)
	call("adam", "POST", "/v1/meal-shopping", `{"date":"2026-12-31","token":"`+preview.Token+`"}`, 200, &diff)
	if len(diff.Added) != 0 || diff.Unchanged != 2 {
		t.Fatalf("repeated export: %+v", diff)
	}
	set("4")
	call("adam", "GET", "/v1/meal-shopping?date=2026-12-31", "", 200, &preview)
	call("adam", "POST", "/v1/meal-shopping", `{"date":"2026-12-31","token":"`+preview.Token+`"}`, 200, nil)
	var l lists.List
	call("adam", "GET", "/v1/lists/"+list, "", 200, &l)
	if l.Open != 2 || l.Items[0].Summary != "rýže (300 g)" || l.Items[1].Summary != "cibule (2 ks)" {
		t.Fatalf("list: %s", l.Text())
	}
	call("cizi", "GET", "/v1/meal-shopping?space=family", "", 404, nil)
	call("panel", "GET", "/v1/meal-shopping", "", 403, nil)

	call("adam", "PUT", "/v1/digest/settings", `{"enabled":true,"time":"06:30"}`, 200, nil)
	var d digest.Digest
	call("adam", "GET", "/v1/digest?audience=family", "", 200, &d)
	if d.Audience != digest.Family {
		t.Fatalf("digest: %+v", d)
	}
	call("adam", "GET", "/v1/digest/settings", "", 200, nil)

	var texts int
	if err := w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit a WHERE to_jsonb(a)::text ILIKE '%rizot%'`).Scan(&texts); err != nil || texts != 0 {
		t.Error("names of dishes in the audit", err)
	}
}
