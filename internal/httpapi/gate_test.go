package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"familyhub/internal/domain"
)

// What the panel gate passes on is marked, and a marked request is taken from
// the token of a panel account only. The mark can only take rights away.
func TestMarkOfThePanelGate(t *testing.T) {
	h := newHub()
	panel := person("nastenka", domain.ProfilePanel, domain.ConnPAT, domain.Access{Space: spaceFamily, Role: domain.RoleMember})
	h.auth.tokens["panel"] = panel
	session := person("nastenka", domain.ProfilePanel, domain.ConnSession, panel.Access...)
	h.auth.tokens["panel-session"] = session
	oauth := person("nastenka", domain.ProfilePanel, domain.ConnOAuth, panel.Access...)
	h.auth.tokens["panel-oauth"] = oauth
	on := true
	h.deps.PanelOn = func() bool { return on }
	private := NewPrivate(h.deps)

	ask := func(method, path, token, mark string) int {
		r := httptest.NewRequest(method, "https://hub.example.test"+path, http.NoBody)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.AddCookie(&http.Cookie{Name: "session", Value: "adam"})
		if mark != "-" {
			r.Header.Set(domain.PanelGateHeader, mark)
		}
		w := httptest.NewRecorder()
		private.ServeHTTP(w, r)
		return w.Code
	}
	for _, mark := range []string{domain.PanelGateValue, "", "forged"} {
		if got := ask("GET", "/v1/me", "panel", mark); got != http.StatusOK {
			t.Errorf("panel token, mark %q: %d", mark, got)
		}
		for _, token := range []string{"adam", "eva", "session", "voice", "child", "narrow", "accountant", "panel-session", "panel-oauth", "nobody", ""} {
			for _, c := range [][2]string{{"GET", "/v1/me"}, {"GET", "/v1/memories"}, {"POST", "/v1/memories"}} {
				if got := ask(c[0], c[1], token, mark); got != http.StatusUnauthorized {
					t.Errorf("%q, mark %q, %s %s: %d", token, mark, c[0], c[1], got)
				}
			}
		}
		for _, path := range []string{"/", "/login", "/mcp", "/metrics", "/healthz", "/static/style.css", "/v1/work/claim", "/v1//me"} {
			if got := ask("GET", path, "panel", mark); got != http.StatusNotFound {
				t.Errorf("marked %s: %d", path, got)
			}
		}
		if got := ask("POST", "/v1/work/claim", "panel", mark); got != http.StatusNotFound {
			t.Errorf("marked worker route: %d", got)
		}
	}
	// Without the mark everything is as before.
	if got := ask("GET", "/v1/me", "eva", "-"); got != http.StatusOK {
		t.Errorf("unmarked personal token: %d", got)
	}
	// Switched off, the Hub takes nothing from the gate at once, also before the
	// container is gone.
	on = false
	if got := ask("GET", "/v1/me", "panel", domain.PanelGateValue); got != http.StatusForbidden {
		t.Errorf("switched off: %d", got)
	}
	if got := ask("GET", "/v1/me", "panel", "-"); got != http.StatusOK {
		t.Errorf("switched off, not through the gate: %d", got)
	}
}
