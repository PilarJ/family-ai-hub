package web

import (
	"net/http"
	"strings"
	"testing"
)

func init() {
	for _, p := range []string{"/subs", "/subs/{id}", "/subs/{id}/price", "/subs/{id}/pause", "/subs/{id}/resume", "/subs/{id}/end"} {
		unconfirmed[p] = "content"
	}
}

func TestSubscriptionPages(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.get("adam", "/subs"), http.StatusOK)
	res := a.post("adam", "/subs", "request_id", "k1", "service", "Vymyšlená televize", "amount", "1 199,90", "currency", "CZK",
		"period", "monthly", "next_payment", "2027-01-03", "space", "private:adam", "category", "family", "auto_renew", "1",
		"trial_end", "", "cancel_by", "2027-01-02", "manage_url", "https://example.org/ucet", "note", "")
	a.status(res, http.StatusSeeOther)
	page := strings.Split(res.Header().Get("Location"), "?")[0]
	body := a.status(a.get("adam", page), http.StatusOK)
	for _, want := range []string{"1 199,90 CZK", "3. 1. 2027", `value="2027-01-02"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	a.status(a.get("bara", page), http.StatusNotFound)
	if body := a.status(a.get("adam", "/subs"), http.StatusOK); !strings.Contains(body, "Vymyšlená televize") || !strings.Contains(body, "ročně") {
		t.Error("list")
	}
	if strings.Contains(a.status(a.get("bara", "/subs"), http.StatusOK), "Vymyšlená") {
		t.Error("another person sees it")
	}
	if !strings.Contains(a.status(a.get("adam", "/today"), http.StatusOK), "Vymyšlená televize: platba") {
		t.Error("no card")
	}
	version := func() string {
		var v string
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT version::text FROM objects WHERE kind='sub'`).Scan(&v))
		return v
	}
	a.status(a.post("adam", page, "version", version(), "service", "Vymyšlená televize", "category", "family", "period", "monthly",
		"next_payment", "2027-01-03", "owner", "adam", "auto_renew", "1", "trial_end", "", "cancel_by", "2027-01-02", "remind_days", "3",
		"manage_url", "", "note", "pozn"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/price", "version", version(), "amount", "1299", "from", "2027-02-01"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/pause", "version", version(), "on", ""), http.StatusSeeOther)
	a.status(a.post("adam", page+"/resume", "version", version()), http.StatusSeeOther)
	a.status(a.post("adam", page+"/end", "version", version(), "on", "2027-03-01"), http.StatusSeeOther)
	a.status(a.post("adam", page+"/end", "version", "1", "on", ""), http.StatusConflict)
	a.status(a.post("bara", page+"/end", "version", version(), "on", ""), http.StatusNotFound)
	a.status(a.get("adam", page), http.StatusOK)
	a.status(a.get("adam", "/subs?ended=1"), http.StatusOK)
}
