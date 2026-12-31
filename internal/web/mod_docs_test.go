package web

import (
	"net/http"
	"strings"
	"testing"
)

func init() {
	for _, p := range []string{"/docs", "/docs/{id}", "/docs/{id}/number", "/docs/{id}/replace", "/warranties", "/warranties/{id}",
		"/warranties/{id}/claims", "/warranties/{id}/claim-steps", "/warranties/{id}/replace", "/warranties/{id}/task"} {
		unconfirmed[p] = "content"
	}
}

func TestDocsPages(t *testing.T) {
	a, w := moduleApp(t)
	follow := func(path string, kv ...string) string {
		res := a.post("adam", path, kv...)
		a.status(res, http.StatusSeeOther)
		return strings.Split(res.Header().Get("Location"), "?")[0]
	}
	doc := follow("/docs", "request_id", "k1", "type", "id", "title", "Vymyšlený průkaz", "number", "111222333444", "valid_to", "2027-01-20")
	body := a.status(a.get("adam", doc), http.StatusOK)
	if strings.Contains(body, "111222333444") || !strings.Contains(body, "3444") {
		t.Error("number not masked")
	}
	if !strings.Contains(a.status(a.post("adam", doc+"/number"), http.StatusOK), "111222333444") {
		t.Error("number not revealed on request")
	}
	a.status(a.get("bara", doc), http.StatusNotFound)
	a.status(a.post("bara", doc+"/number"), http.StatusNotFound)
	if !strings.Contains(a.status(a.get("adam", "/today"), http.StatusOK), "Vymyšlený průkaz") {
		t.Error("no card")
	}
	a.upload("adam", "/records/"+strings.TrimPrefix(doc, "/docs/")+"/files", "file", map[string][]byte{"sken.pdf": []byte("%PDF-1.4 vymyšlený")}, "role", "scan")
	var file string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT id::text FROM files`).Scan(&file))
	a.status(a.get("adam", "/files/"+file), http.StatusOK)
	a.status(a.get("bara", "/files/"+file), http.StatusNotFound)
	a.status(a.post("adam", doc, "version", "0", "title", "Vymyšlený průkaz", "type", "id", "person", "", "issuer", "", "issued_on", "",
		"valid_to", "2027-02-01", "notice_by", "", "note", "", "lead_days", "30", "space", "family", "was_space", "private:adam"), http.StatusSeeOther)
	a.status(a.get("bara", "/files/"+file), http.StatusOK)
	next := follow(doc+"/replace", "title", "Nový průkaz", "valid_to", "2030-01-01")
	a.status(a.get("adam", next), http.StatusOK)

	a.status(a.post("adam", "/warranties", "request_id", "k2", "name", "Pračka"), http.StatusBadRequest) // the end is asked for
	war := follow("/warranties", "request_id", "k3", "name", "Pračka", "purchased_on", "2026-12-01", "months", "24", "space", "family")
	a.status(a.get("bara", war), http.StatusOK)
	follow(war+"/claims", "problem", "Neodčerpá")
	var claim string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT id::text FROM warranty_claims`).Scan(&claim))
	follow(war+"/claim-steps", "claim_id", claim, "state", "accepted", "note", "Uznáno")
	task := follow(war+"/task", "due", "")
	a.status(a.get("adam", task), http.StatusOK)
	follow(war, "version", "0", "name", "Pračka", "purchased_on", "2026-12-01", "shop", "", "serial", "", "conditions", "", "valid_to", "2027-01-15", "invoice", "")
	if !strings.Contains(a.status(a.get("adam", "/today"), http.StatusOK), "Záruka: Pračka") {
		t.Error("ending warranty not on today")
	}
	newWar := follow(war+"/replace", "keep_end", "1")
	if !strings.Contains(a.status(a.get("adam", newWar), http.StatusOK), "Neodčerpá") {
		t.Error("claim history lost")
	}
	a.status(a.get("cizi", war), http.StatusNotFound)
}

// The form of somebody who is not shown the invoice must not detach it.
func TestWarrantyFormKeepsAHiddenInvoice(t *testing.T) {
	a, w := moduleApp(t)
	follow := func(path string, kv ...string) string {
		res := a.post("adam", path, kv...)
		a.status(res, http.StatusSeeOther)
		return strings.Split(res.Header().Get("Location"), "?")[0]
	}
	inv := strings.TrimPrefix(follow("/docs", "type", "invoice", "title", "Soukromá účtenka"), "/docs/")
	war := follow("/warranties", "name", "Pračka", "invoice", inv, "end_unknown", "1", "valid_to", "2028-01-01", "space", "family")
	a.status(a.post("bara", war, "version", "0", "name", "Pračka", "purchased_on", "", "shop", "Obchod", "serial", "", "conditions", "",
		"valid_to", "2028-01-01", "invoice", "", "was_invoice", ""), http.StatusSeeOther)
	var kept int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM warranties WHERE invoice_id=$1`, inv).Scan(&kept))
	if kept != 1 {
		t.Error("the invoice was detached")
	}
}
