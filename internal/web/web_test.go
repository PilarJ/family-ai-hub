package web

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/db/dbtest"
	"familyhub/internal/domain"
)

type app struct {
	t *testing.T
	f *fake
	h http.Handler
}

func newApp(t *testing.T) *app {
	f := newFake()
	return serveApp(t, f, f.config())
}

func serveApp(t *testing.T, f *fake, cfg Config) *app {
	mux := http.NewServeMux()
	New(cfg).Routes(mux)
	return &app{t, f, mux}
}

func (a *app) do(user, method, path string, body io.Reader, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, body)
	if method == http.MethodPost {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	if user != "" {
		r.AddCookie(&http.Cookie{Name: "hub_session", Value: user})
	}
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, r)
	return w
}

func (a *app) get(user, path string) *httptest.ResponseRecorder {
	return a.do(user, http.MethodGet, path, nil)
}

func (a *app) post(user, path string, kv ...string) *httptest.ResponseRecorder {
	form := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		form.Add(kv[i], kv[i+1])
	}
	return a.do(user, http.MethodPost, path, strings.NewReader(form.Encode()))
}

func (a *app) status(w *httptest.ResponseRecorder, want int) string {
	a.t.Helper()
	if w.Code != want {
		a.t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body.String())
	}
	return w.Body.String()
}

func (a *app) unchanged() {
	a.t.Helper()
	if len(a.f.writes) != 0 {
		a.t.Fatalf("unexpected writes: %v", a.f.writes)
	}
}

func (a *app) wroteOnly(want ...string) {
	a.t.Helper()
	if strings.Join(a.f.writes, "|") != strings.Join(want, "|") {
		a.t.Fatalf("writes %v, want %v", a.f.writes, want)
	}
}

var hidden = regexp.MustCompile(`type="hidden" name="([^"]+)" value="([^"]*)"`)

func hiddenFields(body string) (kv []string) {
	for _, m := range hidden.FindAllStringSubmatch(body, -1) {
		kv = append(kv, m[1], html.UnescapeString(m[2]))
	}
	return kv
}

func TestLoginRequired(t *testing.T) {
	a := newApp(t)
	for _, path := range []string{"/", "/memories", "/memories/m-trip", "/tasks", "/approve/tok-1", "/home", "/connections", "/admin", "/audit"} {
		w := a.get("", path)
		a.status(w, http.StatusSeeOther)
		if got, want := w.Header().Get("Location"), "/oauth/login?return_to="+url.QueryEscape(path); got != want {
			t.Errorf("%s: redirect %q, want %q", path, got, want)
		}
	}
	// A dead session is cleared and sent to the login again.
	w := a.get("revoked", "/memories")
	a.status(w, http.StatusSeeOther)
	if !strings.Contains(w.Header().Get("Set-Cookie"), "Max-Age=0") {
		t.Error("stale cookie not cleared")
	}
	a.status(a.post("", "/memories", "text", "x"), http.StatusSeeOther)
	a.unchanged()
}

func TestOnlyBrowserSessionsOfPeople(t *testing.T) {
	a := newApp(t)
	a.status(a.get("pat", "/memories"), http.StatusForbidden)
	a.status(a.get("kuchyn", "/memories"), http.StatusForbidden)
	a.status(a.post("kuchyn", "/memories", "text", "x"), http.StatusForbidden)
	a.status(a.get("", "/invite/speaker"), http.StatusForbidden)
	a.status(a.post("", "/invite/speaker", "password", "dlouhe-heslo-123", "password2", "dlouhe-heslo-123"), http.StatusForbidden)
	a.unchanged()
}

func TestGetNeverMutates(t *testing.T) {
	a := newApp(t)
	for _, path := range []string{"/invite/good", "/approve/tok-1", "/memories/m-trip/delete", "/memories/m-trip/share",
		"/memories/m-trip", "/connections/oauth-adam/revoke", "/tasks/t-boiler", "/tasks/t-boiler/publish"} {
		a.status(a.get("adam", path), http.StatusOK)
	}
	for _, path := range []string{"/logout", "/memories/m-trip/voice", "/tasks/t-boiler/cancel", "/admin/principals/eva/status"} {
		if w := a.get("adam", path); w.Code < 400 {
			t.Errorf("GET %s: %d", path, w.Code)
		}
	}
	a.unchanged()
}

func TestCrossOriginRejected(t *testing.T) {
	a := newApp(t)
	for _, path := range []string{"/memories", "/approve/tok-1", "/invite/good", "/logout", "/memories/m-trip/delete", "/connections/token"} {
		for _, h := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Origin", "https://evil.example"}, {"Origin", "null"}} {
			a.status(a.do("adam", http.MethodPost, path, strings.NewReader("text=x"), h...), http.StatusForbidden)
		}
	}
	a.unchanged()
}

func TestUserContentIsEscaped(t *testing.T) {
	a := newApp(t)
	const evil = `<script>alert(1)</script>"><img src=x>`
	a.f.memories["m-trip"].Text = evil
	a.f.files["a1"] = domain.Attachment{ID: "a1", MemoryID: "m-trip", Filename: evil, CreatedAt: now}
	a.f.proposal.Diff = "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-" + evil + "\n+ok\u202e" + evil + "\n"
	a.f.tasks["t-boiler"].Instruction = evil
	for _, path := range []string{"/memories", "/memories/m-trip", "/memories/m-trip/delete", "/approve/tok-1", "/tasks/t-boiler", "/tasks"} {
		body := a.status(a.get("adam", path), http.StatusOK)
		if strings.Contains(body, "<script>") || strings.Contains(body, "<img") {
			t.Errorf("%s: unescaped content", path)
		}
		if strings.Contains(body, "\u202e") && path == "/approve/tok-1" {
			t.Error("direction override must be spelled out in the diff")
		}
	}
}

func TestAttachmentIsDownloadOnly(t *testing.T) {
	a := newApp(t)
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, _ := mw.CreateFormFile("file", `zlý "soubor".html`)
	_, _ = part.Write([]byte("<script>x</script>"))
	mw.Close()
	a.status(a.do("adam", http.MethodPost, "/memories/m-trip/attachments", &buf, "Content-Type", mw.FormDataContentType()), http.StatusSeeOther)
	w := a.get("adam", "/attachments/a1")
	a.status(w, http.StatusOK)
	cd := w.Header().Get("Content-Disposition")
	if !strings.HasPrefix(cd, "attachment;") || strings.Contains(cd, "\n") {
		t.Errorf("disposition %q", cd)
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Errorf("headers %v", w.Header())
	}
	a.status(a.get("adam", "/attachments/nope"), http.StatusNotFound)

	var big bytes.Buffer
	mw = multipart.NewWriter(&big)
	part, _ = mw.CreateFormFile("file", "big.bin")
	_, _ = part.Write(make([]byte, domain.MaxAttachmentBytes+128<<10))
	mw.Close()
	a.status(a.do("adam", http.MethodPost, "/memories/m-trip/attachments", &big, "Content-Type", mw.FormDataContentType()), http.StatusRequestEntityTooLarge)
}

func TestPrivateNoteSavesDirectly(t *testing.T) {
	a := newApp(t)
	a.status(a.post("adam", "/memories", "space", "private:adam", "text", "tajné"), http.StatusSeeOther)
	a.wroteOnly("memory.save private:adam voice=false")
}

func TestRecipientsConfirmationCannotBeSkipped(t *testing.T) {
	cases := []struct {
		name, path string
		form       []string
		written    []string
	}{
		{"new shared note", "/memories", []string{"space", "family", "text", "výlet\r\nv sobotu", "voice", "1"},
			[]string{"memory.save family voice=true"}},
		{"share excerpt", "/memories/m-gift/share", []string{"space", "parents", "text", "výňatek"},
			[]string{"memory.share m-gift", "memory.save parents voice=false"}},
		{"allow voice", "/memories/m-trip/voice", []string{"voice", "1", "version", "1"}, []string{"memory.update m-trip"}},
		{"publish summary", "/tasks/t-boiler/publish", []string{"text", "Ohřev posouváme na jedenáctou."},
			[]string{"memory.save family voice=false"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newApp(t)
			for _, forged := range [][]string{nil, {"confirm", "1"}, {"confirm", "yes", "confirmed", "true"}} {
				body := a.status(a.post("adam", c.path, append(forged, c.form...)...), http.StatusOK)
				if !strings.Contains(body, "Eva") {
					t.Fatal("recipients not shown")
				}
				a.unchanged()
			}
			shown := hiddenFields(a.status(a.post("adam", c.path, c.form...), http.StatusOK))
			// The token is bound to what was shown: changed text or another person cannot reuse it.
			other := append([]string{}, shown...)
			changed := false
			for i := 0; i+1 < len(other); i += 2 {
				if other[i] == "text" {
					other[i+1], changed = "něco jiného", true
				}
			}
			if changed {
				a.status(a.post("adam", c.path, other...), http.StatusOK)
				a.unchanged()
			}
			if c.path == "/memories" {
				a.status(a.post("eva", c.path, shown...), http.StatusOK)
				a.unchanged()
			}
			a.status(a.post("adam", c.path, shown...), http.StatusSeeOther)
			a.wroteOnly(c.written...)
		})
	}
}

func TestPublishNeedsOwnWords(t *testing.T) {
	a := newApp(t)
	a.status(a.post("adam", "/tasks/t-boiler/publish", "text", a.f.tasks["t-boiler"].Result.Summary), http.StatusBadRequest)
	// Only the requester may publish, even if another parent can see the task.
	a.f.users["eva"].Access = append(a.f.users["eva"].Access, grant("home", domain.RoleHomeAdmin))
	a.status(a.post("eva", "/tasks/t-boiler/publish", "text", "vlastní"), http.StatusForbidden)
	a.unchanged()
}

func TestVersionConflictShowsBoth(t *testing.T) {
	a := newApp(t)
	a.f.memories["m-trip"].Version = 3
	body := a.status(a.post("adam", "/memories/m-trip", "version", "1", "text", "moje nová verze"), http.StatusConflict)
	for _, want := range []string{"moje nová verze", "Karlštejn", `name="version" value="3"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	a.unchanged()
}

func TestProposalDecisionIsBoundToShownVersion(t *testing.T) {
	a := newApp(t)
	page := a.status(a.get("adam", "/memories/m-idea"), http.StatusOK)
	// Who will read it once accepted, not only who reads the proposal now.
	if !strings.Contains(page, "Po přijetí uvidí: <strong>Adam, Eva, Nina</strong>") || !strings.Contains(page, `name="version" value="1"`) {
		t.Fatalf("decision form: %s", page)
	}
	a.f.memories["m-idea"].Text, a.f.memories["m-idea"].Version = "přepsaný návrh", 2
	for _, decision := range []string{"accept", "discard"} {
		body := a.status(a.post("adam", "/memories/m-idea/decide", "decision", decision, "version", "1"), http.StatusConflict)
		for _, want := range []string{"přepsaný návrh", `name="version" value="2"`, "Po přijetí uvidí"} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: conflict page misses %q", decision, want)
			}
		}
	}
	a.unchanged()
	a.status(a.post("adam", "/memories/m-idea/decide", "decision", "accept", "version", "2"), http.StatusSeeOther)
	a.wroteOnly("memory.decide m-idea true")
}

func TestApproval(t *testing.T) {
	a := newApp(t)
	page := a.status(a.get("adam", "/approve/tok-1"), http.StatusOK)
	fp := a.f.proposal.Fingerprint
	for _, want := range []string{fp[:12], a.f.proposal.BaseRevision, "Minimální doba běhu", `class="add"`, `class="del"`, "DEMO", `value="` + fp + `"`} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %q", want)
		}
	}
	a.status(a.post("adam", "/approve/tok-1", "fingerprint", fp, "decision", "approve"), http.StatusBadRequest)
	a.status(a.post("adam", "/approve/tok-1", "fingerprint", "stale", "reviewed", "1", "decision", "approve"), http.StatusConflict)
	a.status(a.post("adam", "/approve/tok-1", "fingerprint", fp, "reviewed", "1"), http.StatusBadRequest)
	a.status(a.get("eva", "/approve/tok-1"), http.StatusNotFound)
	a.status(a.post("eva", "/approve/tok-1", "fingerprint", fp, "reviewed", "1", "decision", "approve"), http.StatusNotFound)
	a.unchanged()

	a.f.proposal.ExpiresAt = now.Add(-time.Minute)
	if body := a.status(a.get("adam", "/approve/tok-1"), http.StatusConflict); strings.Contains(body, `name="decision"`) {
		t.Error("expired proposal still offers a decision")
	}
	a.status(a.post("adam", "/approve/tok-1", "fingerprint", fp, "reviewed", "1", "decision", "approve"), http.StatusConflict)
	a.unchanged()

	a.f.proposal.ExpiresAt = now.Add(time.Hour)
	a.status(a.post("adam", "/approve/tok-1", "fingerprint", fp, "reviewed", "1", "decision", "approve"), http.StatusSeeOther)
	a.wroteOnly("task.decide prop-1 true")
	if a.f.decided != fp {
		t.Error("fingerprint not passed on")
	}
}

func TestRoleMatrix(t *testing.T) {
	a := newApp(t)
	const ok, no, gone = http.StatusOK, http.StatusForbidden, http.StatusNotFound
	for _, c := range []struct {
		path              string
		owner, adult, kid int
	}{
		{"/memories", ok, ok, ok},
		{"/memories/new", ok, ok, ok},
		{"/memories/m-trip", ok, ok, ok},
		{"/memories/m-gift", ok, gone, gone},
		{"/memories/m-trip/delete", ok, ok, no},
		{"/memories/m-trip/share", ok, ok, no},
		{"/tasks", ok, ok, no},
		{"/tasks/t-boiler", ok, gone, no},
		{"/tasks/new?type=ha.propose_change", ok, no, no},
		{"/tasks/new?type=text.summarize", ok, ok, no},
		{"/home", ok, ok, no},
		{"/connections", ok, ok, ok},
		{"/privacy", ok, ok, ok},
		{"/audit", ok, ok, ok},
		{"/admin", ok, no, no},
		{"/admin/principals/nina", ok, no, no},
	} {
		for user, want := range map[string]int{"adam": c.owner, "eva": c.adult, "nina": c.kid} {
			if w := a.get(user, c.path); w.Code != want {
				t.Errorf("%s %s: %d, want %d", user, c.path, w.Code, want)
			}
		}
	}
	for _, c := range []struct {
		user, path string
		form       []string
	}{
		{"nina", "/memories/m-trip", []string{"version", "1", "text", "x"}},
		{"nina", "/memories/m-trip/delete", []string{"version", "1"}},
		{"nina", "/memories/m-idea/decide", []string{"decision", "accept"}},
		{"nina", "/memories/m-trip/voice", []string{"voice", "0", "version", "1"}},
		{"nina", "/connections/token", []string{"name", "x"}},
		{"nina", "/tasks", []string{"type", "text.summarize", "space", "family", "instruction", "x", "key", "k"}},
		{"nina", "/privacy/consent", []string{"space", "family", "consent", "1"}},
		{"eva", "/privacy/consent", []string{"space", "home", "consent", "1"}},
		{"eva", "/admin/principals", []string{"name", "x"}},
		{"eva", "/admin/principals/adam/status", []string{"status", "disabled", "sure", "1"}},
		{"eva", "/admin/principals/adam/connections/oauth-adam/revoke", nil},
		{"eva", "/connections/oauth-adam/revoke", nil},
	} {
		if w := a.post(c.user, c.path, c.form...); w.Code != no && w.Code != gone {
			t.Errorf("%s POST %s: %d", c.user, c.path, w.Code)
		}
	}
	a.unchanged()

	body := a.status(a.get("nina", "/memories"), ok)
	for _, link := range []string{`href="/tasks"`, `href="/home"`, `href="/admin"`, "Dárek"} {
		if strings.Contains(body, link) {
			t.Errorf("child sees %s", link)
		}
	}
}

func TestChildProposes(t *testing.T) {
	a := newApp(t)
	shown := hiddenFields(a.status(a.post("nina", "/memories", "space", "family", "text", "buchty", "voice", "1"), http.StatusOK))
	w := a.post("nina", "/memories", shown...)
	a.status(w, http.StatusSeeOther)
	a.wroteOnly("memory.save family voice=false")
	if !strings.Contains(w.Header().Get("Location"), "msg=proposed") {
		t.Error(w.Header().Get("Location"))
	}
}

func TestAdminActions(t *testing.T) {
	a := newApp(t)
	body := a.status(a.post("adam", "/admin/principals/eva/invite", "password", ownerPass), http.StatusOK)
	if !strings.Contains(body, "http://example.com/invite/secret-invite") {
		t.Error("invite link missing")
	}
	if strings.Contains(a.status(a.get("adam", "/admin/principals/eva"), http.StatusOK), "secret-invite") {
		t.Error("invite token shown again")
	}
	a.status(a.post("adam", "/admin/principals/eva/status", "status", "disabled"), http.StatusBadRequest)
	a.status(a.post("adam", "/admin/principals/adam/status", "status", "disabled", "sure", "1"), http.StatusConflict)
	// What passes the checks is confirmed with the password (see TestStepUp).
	a.f.writes = nil
	a.status(a.post("adam", "/admin/principals/nina/tools", "password", ownerPass), http.StatusSeeOther)
	a.status(a.post("adam", "/admin/principals/nina/tools", "tool", "whoami", "tool", "memory_search", "tool", "memory_save", "tool", "task_create", "password", ownerPass), http.StatusSeeOther)
	a.wroteOnly("principal.tools nina [] nil=false", "principal.tools nina [] nil=true")
}

func TestTokenShownOnceAndOwnSessionRevoke(t *testing.T) {
	a := newApp(t)
	if body := a.status(a.post("adam", "/connections/token", "name", "Studio", "password", ownerPass), http.StatusOK); !strings.Contains(body, "fhp_shown_once") {
		t.Error("token missing")
	}
	if strings.Contains(a.status(a.get("adam", "/connections"), http.StatusOK), "fhp_") {
		t.Error("token shown again")
	}
	w := a.post("adam", "/connections/conn-adam/revoke")
	a.status(w, http.StatusSeeOther)
	if !strings.HasPrefix(w.Header().Get("Location"), "/oauth/login") {
		t.Error("revoking the current session must log out")
	}
}

func TestInvite(t *testing.T) {
	a := newApp(t)
	a.status(a.get("", "/invite/bad"), http.StatusNotFound)
	a.status(a.post("", "/invite/good", "password", "krátké", "password2", "krátké"), http.StatusBadRequest)
	a.status(a.post("", "/invite/good", "password", "dlouhe-heslo-123", "password2", "dlouhe-heslo-124"), http.StatusBadRequest)
	a.unchanged()
	w := a.post("", "/invite/good", "password", "dlouhe-heslo-123", "password2", "dlouhe-heslo-123")
	a.status(w, http.StatusSeeOther)
	a.wroteOnly("invite.accept good")
	if !strings.Contains(w.Header().Get("Set-Cookie"), "hub_session=eva") {
		t.Error("not logged in")
	}
}

func TestDiffLines(t *testing.T) {
	got := diffLines("--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n--- SQL comment\n+++ counter\n ctx\n")
	want := []string{"file", "file", "hunk", "del", "add", "ctx"}
	for i, l := range got {
		if l.Class != want[i] {
			t.Errorf("line %d %q: %s, want %s", i, l.Text, l.Class, want[i])
		}
	}
}

// The catalogue and audit queries run against the real schema.
func TestCatalogueAndAuditFromDatabase(t *testing.T) {
	pool := dbtest.New(t)
	_, err := pool.Exec(context.Background(), `INSERT INTO connector_checks(client,capability,status,checked_at) VALUES
		('Claude Code','memory_search','failed',now()-interval '1 day'),
		('Claude Code','memory_search','verified',now()),
		('claude-ios','memory_save','not_run',now()),
		('claude-code-ha','propose','verified',now()),
		('claude-code-ha','propose','not_run',now()+interval '1 hour'),
		('claude-code-studio','task_claim','verified',now()),
		('claude-code-studio','result_check','verified',now()),
		('chatgpt-dot-iphone','task_create','failed',now()),
		('hubtest','whoami','simulated',now())`)
	if err != nil {
		t.Fatal(err)
	}
	f := newFake()
	if _, err := pool.Exec(context.Background(), `INSERT INTO audit(principal_id,operation,object_id,outcome)
		VALUES(gen_random_uuid(),'principal.create','account-event','ok'),
		(gen_random_uuid(),'foreign.op','x','ok')`); err != nil {
		t.Fatal(err)
	}
	cfg := f.config()
	cfg.Pool = pool
	table, err := New(cfg).connectorTable(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, c := range table {
		for _, k := range c.Checks {
			got[c.Client] = append(got[c.Client], k.Capability+"="+k.Status)
		}
	}
	// The page is Czech: the functions the live guide records are named for people.
	for client, want := range map[string]string{"Claude Code": "odevzdání návrhu=ověřeno,ověření výsledku=ověřeno,převzetí úkolu=ověřeno,čtení paměti=ověřeno", "Dot (OpenAI)": "založení úkolu=selhalo", "Claude (web a iPhone)": "zápis do paměti=neprovedeno", "hubtest": "whoami=simulováno"} {
		slices.Sort(got[client])
		if strings.Join(got[client], ",") != want {
			t.Errorf("%s: %v", client, got[client])
		}
	}
	// audit.List filters by principal UUID, so the fake identity needs a real one.
	f.users["adam"].Principal.ID = "00000000-0000-0000-0000-000000000001"
	f.users["adam"].Access = nil
	mux := http.NewServeMux()
	New(cfg).Routes(mux)
	a := &app{t, f, mux}
	if body := a.status(a.get("adam", "/audit"), http.StatusOK); strings.Contains(body, "account-event") {
		t.Error("own audit shows another principal's event")
	}
	body := a.status(a.get("adam", "/admin"), http.StatusOK)
	if !strings.Contains(body, "account-event") {
		t.Error("owner audit is missing account administration")
	}
	if !strings.Contains(body, "Nedostává práci: nesedí zpracování") {
		t.Error("node problem is not shown")
	}
	// Anything about content the owner cannot read stays hidden.
	if strings.Contains(body, "foreign.op") {
		t.Error("owner audit shows a foreign event that is not administration")
	}
}

// What a person approves must not contain a character they cannot see.
func TestDiffShowsHiddenCharacters(t *testing.T) {
	for _, c := range []rune{0x00A0, 0x202F, 0x3000, 0x200B, 0x200D, 0x202E, 0xFE0F, 0xE0101, 0x034F, 0x3164, 0x2028, 0x07} {
		want := fmt.Sprintf("+a[U+%04X]b", c)
		if got := diffLines("+a" + string(c) + "b\n")[0].Text; got != want {
			t.Errorf("U+%04X: got %q, want %q", c, got, want)
		}
	}
	if got := diffLines("+\tpříliš žluťoučký kůň 🙂\n")[0].Text; got != "+\tpříliš žluťoučký kůň 🙂" {
		t.Errorf("ordinary text changed: %q", got)
	}
}
