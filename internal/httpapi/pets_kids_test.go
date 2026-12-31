package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/mcpapi"
	"familyhub/internal/modules"
)

// Every operation of pets and chores over the interfaces clients use.
func TestPetsAndKidsOverRESTAndMCP(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	d := newHub()
	d.auth.tokens = map[string]*domain.Identity{}
	for name, id := range w.IDs {
		cp := *id
		cp.ConnectionKind = domain.ConnPAT
		d.auth.tokens[name] = &cp
	}
	d.deps.Modules = w.Runner
	d.deps.MCP = mcpapi.New(mcpapi.Config{Version: "test", Memories: d.memories, Tasks: d.tasks, Home: fakeHome{}, Modules: w.Runner})
	h := NewPrivate(d.deps)

	rest := func(who, method, path, body string) map[string]any {
		t.Helper()
		rec := do(h, method, path, who, body)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("%s %s as %s: %d %s", method, path, who, rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	pet := rest("adam", "POST", "/v1/pets", `{"name":"Rex"}`)["id"].(string)
	rest("adam", "PATCH", "/v1/pets/"+pet, `{"version":1,"species":"pes"}`)
	rest("adam", "GET", "/v1/pets", "")
	plan := rest("adam", "POST", "/v1/pets/plans", `{"type":"walk","part":"noon","repeat":{"freq":"daily"}}`)["plan"].(map[string]any)["id"].(string)
	rec := rest("dite", "POST", "/v1/pets/log", `{"type":"feeding","part":"evening"}`)["record"].(map[string]any)["id"].(string)
	rest("adam", "GET", "/v1/pets/status?type=feeding&part=evening", "")
	rest("adam", "GET", "/v1/pets/"+pet, "")
	rest("adam", "DELETE", "/v1/pets/log/"+rec, "")
	rest("adam", "DELETE", "/v1/pets/plans/"+plan, "")
	rest("adam", "POST", "/v1/pets/terms", `{"label":"vzteklina","date":"2027-03-01"}`)
	rest("adam", "POST", "/v1/pets/stock", `{"name":"granule","quantity":2}`)

	chore := rest("adam", "POST", "/v1/kids/chores", `{"title":"Zuby","icon":"teeth","children":["dite"],"points":3,"approval":true,"due":"2026-12-30"}`)["items"].([]any)[0].(map[string]any)["id"].(string)
	task := rest("dite", "GET", "/v1/kids", "")["children"].([]any)[0].(map[string]any)["chores"].([]any)[0].(map[string]any)["task_id"].(string)
	rest("dite", "POST", "/v1/kids/tasks/"+task+"/done", `{}`)
	rest("dite", "POST", "/v1/kids/tasks/"+task+"/undo", `{}`)
	rest("dite", "POST", "/v1/kids/tasks/"+task+"/done", `{}`)
	rest("bara", "POST", "/v1/kids/tasks/"+task+"/approve", `{"approve":true,"round":2}`)
	reward := rest("adam", "POST", "/v1/kids/rewards", `{"title":"Film","icon":"movie","price":2}`)["id"].(string)
	req := rest("dite", "POST", "/v1/kids/rewards/"+reward+"/request", `{}`)["id"].(string)
	rest("adam", "POST", "/v1/kids/requests/"+req, `{"approve":true}`)
	rest("adam", "POST", "/v1/kids/points", `{"child":"dite","delta":1,"reason":"pomoc"}`)
	if got := rest("dite", "GET", "/v1/kids/points", "")["balance"].(float64); got != 2 {
		t.Errorf("balance %v", got)
	}
	rest("adam", "PATCH", "/v1/kids/chores/"+chore, `{"version":1,"active":false}`)
	for _, c := range []struct {
		who, path string
		status    int
	}{{"cizi", "/v1/pets/" + pet, http.StatusNotFound}, {"panel", "/v1/pets/" + pet, http.StatusNotFound}, {"panel", "/v1/kids/points", http.StatusForbidden}} {
		if rec := do(h, "GET", c.path, c.who, ""); rec.Code != c.status {
			t.Errorf("%s %s: %d", c.who, c.path, rec.Code)
		}
	}

	srv := serve(t, h)
	adam := connect(t, srv.URL, "adam")
	res, raw := call(t, adam, "pet_log", map[string]any{"type": "feeding", "part": "evening"})
	if res.IsError {
		t.Fatal(raw)
	}
	res, raw = call(t, adam, "pet_status", map[string]any{"pet": "Rex", "type": "feeding", "part": "evening"})
	if res.IsError || !strings.Contains(raw, "ano, potvrzeno: ") {
		t.Fatal(raw)
	}
	for _, tool := range []string{"pet_list", "kids_board"} {
		if res, raw = call(t, adam, tool, map[string]any{}); res.IsError {
			t.Fatal(raw)
		}
	}
	child := connect(t, srv.URL, "dite")
	tools, err := child.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tools.Tools {
		if x.Name == "kids_approve" || x.Name == "kids_chore_create" || x.Name == "kids_points_adjust" || x.Name == "pet_create" {
			t.Errorf("a child is offered %s", x.Name)
		}
	}
}
