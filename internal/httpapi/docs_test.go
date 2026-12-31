package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/notify"
)

// The acceptance path receipt → warranty → reminder, and every operation of the
// inventory and the documents, over the interface a client uses.
func TestInventoryAndDocsOverREST(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	d := newHub()
	d.auth.tokens = w.IDs
	d.deps.Modules = w.Runner
	h := NewPrivate(d.deps)

	call := func(method, path, body string) map[string]any {
		t.Helper()
		rec := do(h, method, path, "adam", body)
		if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	str := func(m map[string]any, key string) string { s, _ := m[key].(string); return s }
	sub := func(m map[string]any, key string) map[string]any { s, _ := m[key].(map[string]any); return s }

	receipt := str(call("POST", "/v1/documents", `{"type":"invoice","title":"Účtenka za pračku","number":"123456789012"}`), "id")
	saved := sub(call("POST", "/v1/warranties", `{"name":"Pračka","invoice":"`+receipt+`","purchased_on":"2026-12-20","months":24}`), "warranty")
	war := str(saved, "id")
	if got := str(sub(saved, "invoice"), "id"); got != receipt {
		t.Errorf("the warranty points to %q, not to its receipt", got)
	}
	w.SetClock("2028-11-20 09:01") // 30 days before the end
	// Twice: one reminder, delivered once.
	for range 2 {
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
		w.Advance(time.Minute)
	}
	list, _ := call("GET", "/v1/notices", "")["items"].([]any)
	var found []map[string]any
	for _, item := range list {
		if n, _ := item.(map[string]any); str(n, "record_id") == war {
			found = append(found, n)
		}
	}
	if len(found) != 1 || str(found[0], "title") != "Končí záruka: Pračka" || str(found[0], "state") != "sent" ||
		str(sub(found[0], "channels"), "hub") != "sent" {
		t.Errorf("reminder: %v", found)
	}
	var deliveries int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM deliveries d JOIN notices n ON n.id=d.notice_id
		WHERE n.object_id=$1 AND d.state='sent'`, war).Scan(&deliveries))
	if deliveries != 1 {
		t.Errorf("%d deliveries", deliveries)
	}
	w.SetClock("2026-12-30 19:00")

	call("GET", "/v1/documents?all=true", "")
	call("GET", "/v1/documents/"+receipt, "")
	call("POST", "/v1/documents/"+receipt+"/number", `{}`)
	call("PATCH", "/v1/documents/"+receipt, `{"note":"v šanonu"}`)
	call("POST", "/v1/documents/"+receipt+"/replace", `{"title":"Opravná faktura"}`)
	call("GET", "/v1/warranties?ending_days=800", "")
	call("GET", "/v1/warranties/"+war, "")
	call("PATCH", "/v1/warranties/"+war, `{"shop":"Obchod"}`)
	call("POST", "/v1/warranties/"+war+"/claims", `{"problem":"Netočí se"}`)
	call("POST", "/v1/warranties/"+war+"/claim-steps", `{"state":"accepted"}`)
	call("POST", "/v1/warranties/"+war+"/task", `{}`)
	call("POST", "/v1/warranties/"+war+"/replace", `{"months":24}`)

	box := str(sub(call("POST", "/v1/inventory", `{"name":"Modrý box","type":"box"}`), "item"), "id")
	thing := str(sub(call("POST", "/v1/inventory", `{"name":"Vrtáky"}`), "item"), "id")
	call("POST", "/v1/inventory-moves", `{"item":"vrtáky","to":"modrého boxu"}`)
	call("GET", "/v1/inventory?query=vrt%C3%A1ky", "")
	call("GET", "/v1/inventory/"+thing, "")
	call("PATCH", "/v1/inventory/"+box, `{"aliases":["modrá krabice"]}`)
	call("POST", "/v1/inventory-loans", `{"item":"vrtáky","to":"Soused"}`)
	call("POST", "/v1/inventory-returns", `{"item":"vrtáky"}`)
}
