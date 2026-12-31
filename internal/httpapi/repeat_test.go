package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/mcpapi"
	"familyhub/internal/modules"
)

// One request repeated by another client is the same one, however each of them
// writes a number.
func TestRepeatedRequestAcrossRESTAndMCP(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	id := *w.IDs["adam"]
	id.ConnectionKind = domain.ConnPAT
	h := NewPrivate(Deps{Auth: &fakeAuth{tokens: map[string]*domain.Identity{"adam": &id}}, Modules: w.Runner, Audience: domain.AudiencePrivate, BaseURL: base,
		MCP: mcpapi.New(mcpapi.Config{Version: "test", Modules: w.Runner})})
	l := famtest.Do[lists.Summary](w, "adam", "list_create", famtest.Args{"name": "Lidl"})
	item := famtest.Do[lists.Added](w, "adam", "list_item_add", famtest.Args{"list": l.ID, "items": []famtest.Args{{"text": "tři mléka"}}}).Added[0]
	rest := func(quantity string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, request("PATCH", "/v1/list-items/"+item.ID, "adam", `{"version":1,"quantity":`+quantity+`,"request_id":"q"}`))
		if rec.Code != 200 {
			t.Errorf("REST %s: %d %s", quantity, rec.Code, rec.Body)
		}
	}
	rest("-0")
	rest("0")
	rest("0.0")
	rest("-0.0")
	s := connect(t, serve(t, h).URL, "adam")
	for _, quantity := range []any{0, -0.0, 0.0} {
		if res, raw := call(t, s, "list_item_update", map[string]any{"id": item.ID, "version": 1, "quantity": quantity, "request_id": "q"}); res.IsError || !strings.Contains(raw, item.ID) {
			t.Errorf("MCP %v: %s", quantity, raw)
		}
	}
}
