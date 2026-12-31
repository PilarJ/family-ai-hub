package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/modules"
)

// The REST contract the Home Assistant integration will rely on.
func TestShoppingListREST(t *testing.T) {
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
	var created lists.Summary
	call("adam", "POST", "/v1/lists", `{"name":"Lidl","space":"family"}`, 201, &created)
	var added lists.Added
	call("adam", "POST", "/v1/list-items", `{"list":"`+created.ID+`","items":[{"text":"dvě mléka"},{"text":"mléko"}],"request_id":"a"}`, 201, &added)
	id := added.Added[0].ID
	call("adam", "POST", "/v1/list-items", `{"list":"`+created.ID+`","items":[{"text":"dvě mléka"},{"text":"mléko"}],"request_id":"a"}`, 200, nil)

	var all lists.Lists
	call("adam", "GET", "/v1/lists", "", 200, &all)
	if len(all.Items) != 1 || all.Items[0].Open != 2 {
		t.Fatalf("lists: %+v", all)
	}
	var one struct {
		Items []map[string]any `json:"items"`
	}
	call("adam", "GET", "/v1/lists/"+created.ID, "", 200, &one)
	for _, key := range []string{"id", "version", "summary", "state"} {
		if _, ok := one.Items[0][key]; !ok {
			t.Errorf("item lacks %s", key)
		}
	}
	var item lists.Item
	call("adam", "PATCH", "/v1/list-items/"+id, `{"version":1,"quantity":3}`, 200, &item)
	call("adam", "PATCH", "/v1/list-items/"+id, `{"version":1,"quantity":4}`, 409, nil)
	var changed lists.Changed
	call("adam", "POST", "/v1/list-items/check", `{"ids":["`+id+`"]}`, 200, &changed)
	call("adam", "POST", "/v1/list-items/uncheck", `{"ids":["`+id+`"]}`, 200, &changed)
	call("adam", "POST", "/v1/list-items/remove", `{"ids":["`+id+`"]}`, 200, &changed)
	call("adam", "POST", "/v1/list-items/uncheck", `{"list":"`+created.ID+`"}`, 200, &changed)
	call("adam", "POST", "/v1/list-items/merge", `{"ids":["`+id+`","`+added.Added[1].ID+`"]}`, 200, &item)
	if item.Summary != "mléka (3 ks)" {
		t.Errorf("merged: %s", item.Summary)
	}
	call("adam", "PATCH", "/v1/lists/"+created.ID, `{"version":1,"archived":true}`, 200, nil)
	call("cizi", "GET", "/v1/lists/"+created.ID, "", 404, nil)
	call("panel", "GET", "/v1/lists/"+created.ID, "", 404, nil)

	var texts int
	if err := w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM audit a WHERE to_jsonb(a)::text ILIKE '%mlék%'`).Scan(&texts); err != nil || texts != 0 {
		t.Error("names of goods in the audit", err)
	}
}
