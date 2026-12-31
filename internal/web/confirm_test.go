package web

// An order with a stale sign-in, and the same order pressed more than once.

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/httpapi"
	"familyhub/internal/identity"
	"familyhub/internal/oauth"
)

// order prepares a tool that waits for a person and one order of it; it returns
// the page of the confirmation and the hash the page sends back.
func (h *mcpHub) order() (path, hash string) {
	h.t.Helper()
	p, id := h.server("household", "none")
	h.to(h.post("adam", p+"/test"))
	tool := h.approve(p, id, "order", "order")
	h.to(h.sure("adam", p+"/grants", "tool", tool, "g", tool+"/adam"))
	answer, err := h.s.Call(context.Background(), h.ids["adam-ai"], "shop__order", json.RawMessage(`{"qty":1}`))
	if err != nil {
		h.t.Fatal(err)
	}
	path = strings.TrimPrefix(answer.Confirmation.URL, "http://hub.test")
	m := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(h.page("adam", path))
	if m == nil {
		h.t.Fatal("no form")
	}
	return path, m[1]
}

func TestMCPSignInAgainAndConfirmTheSameOrder(t *testing.T) {
	h := newMCPHub(t)
	path, hash := h.order()
	ctx := context.Background()

	// The pages with real accounts and the real sign-in.
	accounts := identity.New(h.pool)
	invite, _, err := accounts.CreateInvite(ctx, h.ids["adam"], "adam", 0)
	if err != nil {
		t.Fatal(err)
	}
	const password = "dlouhe-heslo-adama-1"
	token, _, err := accounts.AcceptInvite(ctx, invite, password, domain.AudiencePrivate)
	if err != nil {
		t.Fatal(err)
	}
	as, err := oauth.New(oauth.Config{Pool: h.pool, Identity: accounts, Audience: domain.AudiencePrivate, BaseURL: "http://hub.test"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := h.cfg
	cfg.Sessions, cfg.SessionToken, cfg.SetSession, cfg.ClearSession = accounts, as.SessionToken, as.SetSession, as.ClearSession
	h.app.h = httpapi.NewPrivate(httpapi.Deps{BaseURL: "http://hub.test", OAuthRoutes: as.Routes, UIRoutes: New(cfg).Routes})
	cookie := func(token string) string {
		w := httptest.NewRecorder()
		as.SetSession(w, token, false)
		c := w.Result().Cookies()[0]
		return c.Name + "=" + c.Value
	}
	do := func(cookie, method, target string, form url.Values) *httptest.ResponseRecorder {
		return h.do("", method, "http://hub.test"+target, strings.NewReader(form.Encode()), "Cookie", cookie)
	}

	old := cookie(token)
	h.exec(`UPDATE connections SET created_at=now()-interval '20 minutes' WHERE kind='session'`)
	body := h.status(do(old, http.MethodPost, path+"/confirm", url.Values{"hash": {hash}}), http.StatusForbidden)
	link := regexp.MustCompile(`href="(/oauth/login\?return_to=[^"]+)"`).FindStringSubmatch(body)
	if link == nil || h.orders.Load() != 0 {
		t.Fatal("no way to sign in again, or sent:", body)
	}
	login := h.status(do(old, http.MethodGet, html.UnescapeString(link[1]), nil), http.StatusOK)
	has(t, login, `value="`+path+`"`, `type="password"`)
	w := do(old, http.MethodPost, "/oauth/login", url.Values{"name": {"adam"}, "password": {password}, "return_to": {path}})
	if to := h.to(w); to != path {
		t.Fatal("back to", to)
	}
	var fresh string
	for _, c := range w.Result().Cookies() {
		if c.Value != "" && strings.HasPrefix(old, c.Name+"=") {
			fresh = c.Name + "=" + c.Value
		}
	}
	has(t, h.status(do(fresh, http.MethodGet, path, nil), http.StatusOK), `value="`+hash+`"`)
	h.to(do(fresh, http.MethodPost, path+"/confirm", url.Values{"hash": {hash}}))
	has(t, h.status(do(fresh, http.MethodGet, path, nil), http.StatusOK), "objednáno", "odesláno")
	if h.orders.Load() != 1 {
		t.Fatal("orders:", h.orders.Load())
	}
}

func TestMCPAnOrderIsSentOnce(t *testing.T) {
	h := newMCPHub(t)
	path, hash := h.order()
	other := *h.ids["adam"]
	if err := h.pool.QueryRow(context.Background(), `INSERT INTO connections(principal_id,kind,client_name,audience)
		VALUES($1,'session','test','private') RETURNING id::text`, other.Principal.ID).Scan(&other.ConnectionID); err != nil {
		t.Fatal(err)
	}
	h.ids["adam2"] = &other

	// A double click in each of two browsers, all at once.
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = h.post([]string{"adam", "adam2"}[i%2], path+"/confirm", "hash", hash).Code
		}()
	}
	wg.Wait()
	sent := 0
	for _, code := range codes {
		switch code {
		case http.StatusSeeOther:
			sent++
		case http.StatusConflict:
		default:
			t.Error("status", code)
		}
	}
	if sent != 1 || h.orders.Load() != 1 {
		t.Fatal("confirmed", sent, "sent", h.orders.Load())
	}
	// Later presses, and a refusal, change nothing.
	h.status(h.post("adam2", path+"/confirm", "hash", hash), http.StatusConflict)
	h.status(h.post("adam2", path+"/reject"), http.StatusConflict)
	if h.orders.Load() != 1 || h.count(`SELECT count(*) FROM mcp_confirmations WHERE state='done'`) != 1 {
		t.Fatal("changed afterwards")
	}
}

func TestMCPARepeatedOrderIsWarnedAbout(t *testing.T) {
	h := newMCPHub(t)
	path, hash := h.order()
	if page := h.page("adam", path); strings.Contains(page, `name="again"`) {
		t.Fatal("warned before anything was sent")
	}
	h.to(h.post("adam", path+"/confirm", "hash", hash))
	answer, err := h.s.Call(context.Background(), h.ids["adam-ai"], "shop__order", json.RawMessage(`{"qty":1}`))
	if err != nil {
		t.Fatal(err)
	}
	second := strings.TrimPrefix(answer.Confirmation.URL, "http://hub.test")
	page := html.UnescapeString(h.page("adam", second))
	for _, want := range []string{"už mohla proběhnout", "odesláno", `name="again" value="1" required`} {
		if !strings.Contains(page, want) {
			t.Error("missing", want)
		}
	}
	again := regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`).FindStringSubmatch(page)[1]
	h.status(h.post("adam", second+"/confirm", "hash", again), http.StatusConflict)
	if h.orders.Load() != 1 {
		t.Fatal("sent without the tick", h.orders.Load())
	}
	h.to(h.post("adam", second+"/confirm", "hash", again, "again", "1"))
	if h.orders.Load() != 2 {
		t.Error(h.orders.Load())
	}
}
