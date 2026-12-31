package web

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

type stepUpAction struct {
	path  string
	form  []string
	wrote string
}

// The routes of these paths go through stepUp.
var stepUpActions = []stepUpAction{
	{"/admin/principals", []string{"name", "nova", "display_name", "Nova", "profile", "adult", "home_role", "home_admin"}, "principal.create"},
	{"/admin/principals/eva/status", []string{"status", "disabled", "sure", "1"}, "principal."},
	{"/admin/principals/nina/status", []string{"status", "active"}, "principal."},
	{"/admin/principals/nina/tools", []string{"tool", "whoami"}, "principal.tools"},
	{"/admin/principals/eva/grant", []string{"space", "home", "role", "home_admin"}, "grant"},
	{"/admin/principals/eva/grant", []string{"space", "family", "revoke", "1"}, "revoke-grant"},
	{"/connections/token", []string{"name", "Studio"}, "pat.create"},
	{"/admin/principals/nina/invite", nil, "invite.create"},
}

// What else a browser may POST: confirmed by its own form, or needing no
// confirmation at all. A new route has to be put here or above.
var (
	confirmedInline = map[string]string{ // with the test that proves it
		"/account/password":        "TestOwnResetAndPasswordChange",
		"/settings/home":           "TestHomeAssistantChangeIsConfirmed",
		"/settings/remote":         "TestRemoteAccess",
		"/settings/remote/token":   "TestRemoteAccess",
		"/settings/update/window":  "TestUpdateWindowAndExternalOwner",
		"/settings/update/install": "TestUpdateRequests",

		"/settings/mcp/add":                         "TestMCPOwnerAddsAServerAndDecidesAboutItsTools",
		"/settings/mcp/{id}/remove":                 "TestMCPOwnerAddsAServerAndDecidesAboutItsTools",
		"/settings/mcp/{id}/client":                 "TestMCPAnUnreadableClientCanBeEnteredAgain",
		"/settings/mcp/{id}/decide":                 "TestMCPOwnerDecidesAboutManyToolsAtOnce",
		"/settings/mcp/{id}/grants":                 "TestMCPOwnerAddsAServerAndDecidesAboutItsTools",
		"/settings/mcp/{id}/tools/{tool}/approve":   "TestMCPOwnerAddsAServerAndDecidesAboutItsTools",
		"/settings/mcp/{id}/enabled":                "TestMCPLocalApps; switching off asks nothing",
		"/settings/mcp/app":                         "TestMCPLocalApps",
		"/settings/mcp/{id}/app":                    "TestMCPLocalApps",
		"/connections/mcp/accounts/{id}/secret":     "TestMCPMembersSeeOnlyTheirOwn",
		"/connections/mcp/accounts/{id}/disconnect": "TestMCPMembersSeeOnlyTheirOwn",
		"/connections/mcp/offered/{id}":             "TestMCPMembersSeeOnlyTheirOwn",
		"/connections/mcp/accounts/{id}/link":       "TestMCPLinkingAsks",
	}
	unconfirmed = map[string]string{ // with the reason
		"/logout": "ends access",

		"/settings/mcp/{id}/test":                          "reads the tools; new and changed ones wait for a decision",
		"/settings/mcp/{id}/tools/{tool}/block":            "takes access away",
		"/connections/mcp/confirmations/{id}/confirm":      "the service wants a sign-in from the last 15 minutes",
		"/connections/mcp/confirmations/{id}/reject":       "sends nothing",
		"/invite/{token}":                                  "not signed in; the invitation is the proof",
		"/memories":                                        "own content",
		"/memories/{id}":                                   "own content",
		"/memories/{id}/attachments":                       "own content",
		"/memories/{id}/decide":                            "content",
		"/memories/{id}/delete":                            "content",
		"/memories/{id}/share":                             "content",
		"/memories/{id}/voice":                             "content",
		"/search":                                          "reads only",
		"/search/save":                                     "own private note",
		"/tasks":                                           "content",
		"/tasks/{id}/cancel":                               "content",
		"/tasks/{id}/publish":                              "content",
		"/tasks/{id}/resolve":                              "content",
		"/approve/{token}":                                 "its own one-time approval link and check",
		"/connections/{id}/revoke":                         "takes access away",
		"/admin/principals/{name}/connections/{id}/revoke": "takes access away",
		"/privacy/consent":                                 "consent to cloud processing, as before",
		"/settings/parts":                                  "which parts run, not who may sign in",
		"/settings/home/disconnect":                        "takes access away",
		"/settings/home/entities":                          "which values are read, not who may sign in",
		"/settings/remote/disable":                         "closing is the safe direction",
		"/settings/update/check":                           "changes nothing",
	}
)

func TestEveryPostIsClassified(t *testing.T) {
	sources, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	routes := map[string]bool{}
	for _, name := range sources {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		// However a route is registered, its pattern is a string literal.
		for _, m := range regexp.MustCompile(`"POST (/[^"]*)"`).FindAllStringSubmatch(string(raw), -1) {
			routes[m[1]] = true
		}
	}
	if len(routes) < 30 {
		t.Fatal("routes not found", len(routes))
	}
	seen := map[string]bool{}
	for route := range routes {
		pattern := regexp.MustCompile("^" + regexp.MustCompile(`\\\{[^}]*\\\}`).ReplaceAllString(regexp.QuoteMeta(route), "[^/]+") + "$")
		n := 0
		if slices.ContainsFunc(stepUpActions, func(a stepUpAction) bool { return pattern.MatchString(a.path) }) {
			n++
		}
		for _, list := range []map[string]string{confirmedInline, unconfirmed} {
			if _, ok := list[route]; ok {
				n++
				seen[route] = true
			}
		}
		if n != 1 {
			t.Errorf("POST %s is listed %d times; a new route must say whether it asks who is there", route, n)
		}
	}
	for _, list := range []map[string]string{confirmedInline, unconfirmed} {
		for route := range list {
			if !seen[route] {
				t.Errorf("no such route: %s", route)
			}
		}
	}
}

// Every browser action that makes a login or changes rights asks who is there.
func TestStepUp(t *testing.T) {
	a := newApp(t)
	var external, recent bool
	cfg := a.f.config()
	cfg.ExternalSignIn = func(context.Context, *domain.Identity) (bool, bool, error) { return external, external && recent, nil }
	a = serveApp(t, a.f, cfg)
	wrote := func(prefix string) bool {
		for _, w := range a.f.writes {
			if strings.HasPrefix(w, prefix) {
				return true
			}
		}
		return false
	}
	for _, c := range stepUpActions {
		a.f.writes = nil
		// First the question, with everything that was chosen kept.
		body := a.status(a.post("adam", c.path, c.form...), http.StatusOK)
		if !strings.Contains(body, `type="password"`) || !strings.Contains(body, `action="`+c.path+`"`) {
			t.Errorf("%s: no question: %s", c.path, body)
		}
		for i := 0; i < len(c.form); i += 2 {
			if !strings.Contains(body, `name="`+c.form[i]+`" value="`+c.form[i+1]+`"`) {
				t.Errorf("%s: %s lost", c.path, c.form[i])
			}
		}
		if body := a.status(a.post("adam", c.path, append([]string{"password", "spatne"}, c.form...)...), http.StatusBadRequest); strings.Contains(body, `value="spatne"`) {
			t.Error("password echoed")
		}
		if wrote(c.wrote) {
			t.Errorf("%s: done without confirmation: %v", c.path, a.f.writes)
		}
		if w := a.post("adam", c.path, append([]string{"password", ownerPass}, c.form...)...); w.Code >= 400 || !wrote(c.wrote) {
			t.Errorf("%s: %d %v", c.path, w.Code, a.f.writes)
		}
		// An account without a password signs in again instead.
		external, recent, a.f.writes = true, false, nil
		body = a.status(a.post("adam", c.path, append([]string{"password", ownerPass}, c.form...)...), http.StatusOK)
		if wrote(c.wrote) || !strings.Contains(body, "/oauth/oidc/start?reauth=1&amp;return_to=/") || strings.Contains(body, `type="password"`) {
			t.Errorf("%s external: %v %s", c.path, a.f.writes, body)
		}
		recent = true
		if w := a.post("adam", c.path, c.form...); w.Code >= 400 || !wrote(c.wrote) {
			t.Errorf("%s external recent: %d", c.path, w.Code)
		}
		external = false
	}
}

func TestOwnResetAndPasswordChange(t *testing.T) {
	a := newApp(t)
	body := a.status(a.get("adam", "/admin/principals/adam"), http.StatusOK)
	if strings.Contains(body, `/admin/principals/adam/invite"`) || !strings.Contains(body, "./hub invite") {
		t.Error("own reset offered", body)
	}
	a.status(a.post("adam", "/admin/principals/adam/invite"), http.StatusForbidden)
	a.unchanged()

	if body := a.status(a.get("eva", "/connections"), http.StatusOK); !strings.Contains(body, `action="/account/password"`) {
		t.Fatal("no way to change the password")
	}
	change := func(want int, old, next, again string) {
		t.Helper()
		a.status(a.post("adam", "/account/password", "password", old, "new", next, "again", again), want)
	}
	change(http.StatusBadRequest, "spatne", "nove-dlouhe-heslo", "nove-dlouhe-heslo")
	change(http.StatusBadRequest, ownerPass, "kratke", "kratke")
	change(http.StatusBadRequest, ownerPass, "nove-dlouhe-heslo", "jine-dlouhe-heslo")
	a.unchanged()
	change(http.StatusSeeOther, ownerPass, "nove-dlouhe-heslo", "nove-dlouhe-heslo")
	a.wroteOnly("password.change adam")
}
