package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/settings"
)

// helper writes status.json as the host helper would.
func (s *settingsApp) helper(seen time.Duration, fields string) {
	s.t.Helper()
	s.raw(settings.StatusFile, fmt.Sprintf(`{"helper_seen":%q,"installed":"1.1.0"%s}`,
		time.Now().Add(-seen).UTC().Format(time.RFC3339), fields))
}

func (s *settingsApp) raw(name, content string) {
	s.t.Helper()
	path := filepath.Join(string(s.dir), name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

const available = `,"state":"idle","available":{"version":"1.2.0","notes_url":"https://github.com/example/hub/releases/tag/v1.2.0","published":"2026-12-28T10:00:00Z"}`

func (s *settingsApp) request() settings.Request {
	s.t.Helper()
	r, err := s.dir.Request()
	if err != nil {
		s.t.Fatal(err)
	}
	return r
}

func TestUpdatePageStates(t *testing.T) {
	s := newSettingsApp(t, false)
	page := func(want ...string) string {
		t.Helper()
		body := s.status(s.get("adam", "/settings/update"), 200)
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("missing %q in %.3000s", w, body)
			}
		}
		return body
	}
	page("./hub update-agent enable")
	s.helper(11*time.Minute, available)
	if body := page("./hub update-agent enable"); strings.Contains(body, "/settings/update/install") {
		t.Error("offers an update nobody would run")
	}
	s.helper(time.Minute, `,"state":"idle","check_error":"zdroj aktualizací zatím není nastavený"`)
	page("zdroj aktualizací zatím není nastavený")
	s.helper(time.Minute, `,"state":"idle","last_check":"2026-12-29T08:00:00Z"`)
	page("Máte nejnovější verzi", "1.1.0")
	s.helper(time.Minute, available)
	page("1.2.0", "releases/tag/v1.2.0", "/settings/update/install", `type="password"`)
	s.helper(time.Minute, available+`,"failed_versions":["1.2.0"],"last":{"action":"update","version":"1.2.0","result":"rolled_back","message":"Nová verze nenaběhla.","at":"2026-12-29T08:00:00Z"}`)
	page("vrátili", "Nová verze nenaběhla.", "Zkusit znovu")

	// Whatever the file says, the page stays a page.
	for _, broken := range []string{"{", `{"state":7}`, `{"a":"` + strings.Repeat("x", 80<<10) + `"}`} {
		s.raw(settings.StatusFile, broken)
		page("nejde přečíst")
	}
	s.helper(time.Minute, `,"state":"exploding","check_error":"<script>alert(1)</script>"`)
	body := page("nerozumí", "&lt;script&gt;")
	if strings.Contains(body, "<script>") {
		t.Error("markup from the status file")
	}
}

// The clock of both sides counts whole seconds: what the helper finished in the
// second of a new request is not the answer to it.
func TestRequestInTheSecondOfAnOlderResult(t *testing.T) {
	for _, c := range []struct{ action, version, before string }{
		{settings.ActionCheck, "", `,"last_check":%q`},
		{settings.ActionUpdate, "1.2.0", `,"last":{"action":"check","result":"ok","message":"x","at":%q}`},
	} {
		s := newSettingsApp(t, false)
		r, err := s.dir.SaveRequest(c.action, c.version, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		s.helper(0, available+fmt.Sprintf(c.before, r.At.Format(time.RFC3339)))
		if body := s.status(s.get("adam", "/settings/update"), 200); !strings.Contains(body, "Čeká se, až si požadavek převezme") {
			t.Errorf("%s: a waiting request is shown as handled", c.action)
		}
		s.helper(0, available+fmt.Sprintf(`,"request_id":%q`, r.ID))
		if body := s.status(s.get("adam", "/settings/update"), 200); strings.Contains(body, "Čeká se, až si požadavek převezme") {
			t.Errorf("%s: a handled request is shown as waiting", c.action)
		}
	}
}

func TestUpdateRequests(t *testing.T) {
	s := newSettingsApp(t, false)
	install := func(want int, kv ...string) string {
		t.Helper()
		return s.status(s.post("adam", "/settings/update/install", kv...), want)
	}
	s.helper(time.Minute, available)
	install(400, "version", "1.2.0", "password", "spatne-heslo-123")
	install(400, "version", "1.3.0", "password", ownerPass) // not the offered one
	install(400, "version", "", "password", ownerPass)
	if s.files() != "host/status.json" || len(s.audit.entries) != 0 {
		t.Fatal(s.files(), s.audit.entries)
	}
	install(303, "version", "1.2.0", "password", ownerPass)
	first := s.request()
	if first.Action != "update" || first.Version != "1.2.0" || len(s.audit.entries) != 1 {
		t.Fatalf("%+v %v", first, s.audit.entries)
	}
	// A second click while it waits writes nothing new.
	body := s.status(s.get("adam", "/settings/update"), 200)
	if !strings.Contains(body, `<noscript><meta http-equiv="refresh"`) || !strings.Contains(body, `src="/static/refresh.js"`) || strings.Contains(body, "/settings/update/install") {
		t.Error("waiting state", body)
	}
	install(400, "version", "1.2.0", "password", ownerPass)
	s.status(s.post("adam", "/settings/update/check"), 400)
	if s.request() != first {
		t.Fatal("request replaced")
	}

	// The api restarts in the middle: a new process reads the same files.
	again := newSettingsApp(t, false)
	again.dir = s.dir
	s.helper(3*time.Minute, `,"state":"updating","request_id":"`+first.ID+`"`)
	body = s.status(s.get("adam", "/settings/update"), 200)
	if !strings.Contains(body, `http-equiv="refresh"`) || !strings.Contains(body, "Instaluje se") {
		t.Error("in progress state", body)
	}
	// A long installation does not look like a missing helper.
	s.helper(20*time.Minute, `,"state":"updating","request_id":"`+first.ID+`"`)
	if body = s.status(s.get("adam", "/settings/update"), 200); !strings.Contains(body, "Instaluje se") {
		t.Error("long update", body)
	}

	// Finished.
	s.helper(time.Minute, `,"state":"idle","request_id":"`+first.ID+`","last":{"action":"update","version":"1.2.0","result":"ok","message":"Hotovo.","at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`)
	body = s.status(s.get("adam", "/settings/update"), 200)
	if strings.Contains(body, `http-equiv="refresh"`) || strings.Contains(body, "refresh.js") || !strings.Contains(body, "Hotovo.") {
		t.Error("finished state", body)
	}

	// An expired request is reported and can be repeated.
	old, _ := json.Marshal(settings.Request{ID: first.ID, Action: "check", At: time.Now().Add(-11 * time.Minute).UTC()})
	s.raw(settings.RequestFile, string(old))
	s.helper(time.Minute, `,"state":"idle"`)
	if body = s.status(s.get("adam", "/settings/update"), 200); !strings.Contains(body, "nepřevzal") {
		t.Error("expired request not reported", body)
	}
	s.status(s.post("adam", "/settings/update/check"), http.StatusSeeOther)
	if r := s.request(); r.Action != "check" || r.ID == first.ID {
		t.Fatalf("%+v", r)
	}
}

// Automatic updates and a waiting check leave the button where it is.
func TestInstallByHandWithAutomaticUpdates(t *testing.T) {
	s := newSettingsApp(t, false)
	if err := s.dir.SaveUpdate(settings.Update{Mode: "auto", WindowStart: "03:00", WindowEnd: "05:00"}); err != nil {
		t.Fatal(err)
	}
	s.helper(time.Minute, available)
	offered := func(want bool) {
		t.Helper()
		body := s.status(s.get("adam", "/settings/update"), 200)
		if strings.Contains(body, "/settings/update/install") != want {
			t.Fatalf("install form offered: %v, want %v", !want, want)
		}
	}
	offered(true)
	s.status(s.post("adam", "/settings/update/check"), http.StatusSeeOther)
	offered(true)
	s.helper(0, strings.Replace(available, `"idle"`, `"checking"`, 1))
	offered(true)
	s.status(s.post("adam", "/settings/update/install", "version", "1.2.0", "password", ownerPass), http.StatusSeeOther)
	r := s.request()
	if r.Action != settings.ActionUpdate || r.Version != "1.2.0" {
		t.Fatalf("%+v", r)
	}
	// The end of the replaced check is not the answer to the installation.
	s.helper(0, available+`,"last":{"action":"check","result":"ok","message":"x","at":"`+time.Now().Add(5*time.Second).UTC().Format(time.RFC3339)+`"}`)
	offered(false)
	// Another wish is not replaced.
	if _, err := s.dir.SaveRequest(settings.ActionParts, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	offered(false)
	s.status(s.post("adam", "/settings/update/install", "version", "1.2.0", "password", ownerPass), 400)
}

func TestUpdateWindowAndExternalOwner(t *testing.T) {
	s := newSettingsApp(t, false)
	s.status(s.post("adam", "/settings/update/window", "mode", "auto", "window_start", "3", "window_end", "05:00"), 400)
	choose := func(want int, mode, from string, kv ...string) string {
		t.Helper()
		return s.status(s.post("adam", "/settings/update/window", append([]string{"mode", mode, "window_start", from, "window_end", "05:00"}, kv...)...), want)
	}
	saved := func(mode, from string) {
		t.Helper()
		if u, err := s.dir.Update(); err != nil || u != (settings.Update{Mode: mode, WindowStart: from, WindowEnd: "05:00"}) {
			t.Fatal(u, err)
		}
	}
	// Turning automatic updates on needs the password, the rest does not.
	choose(400, "auto", "01:00")
	choose(400, "auto", "01:00", "password", "spatne")
	choose(303, "manual", "02:00")
	saved("manual", "02:00")
	choose(303, "auto", "01:00", "password", ownerPass)
	saved("auto", "01:00")
	choose(303, "auto", "03:00")
	saved("auto", "03:00")
	choose(303, "manual", "03:00")
	s.external = true
	// Without a waiting version the way to sign in again is offered too.
	if body := s.status(s.get("adam", "/settings/update"), 200); !strings.Contains(body, "return_to=/settings/update%3Freauth%3D1") {
		t.Error("no way to confirm", body)
	}
	choose(400, "auto", "01:00")
	s.recent = true
	choose(303, "auto", "01:00")
	s.recent = false
	s.helper(time.Minute, available)
	body := s.status(s.get("adam", "/settings/update"), 200)
	if !strings.Contains(body, "return_to=/settings/update%3Freauth%3D1") || strings.Contains(body, `type="password"`) {
		t.Error("external owner", body)
	}
	if body = s.status(s.get("adam", "/settings/update?reauth=1"), 200); !strings.Contains(body, "./hub update") {
		t.Error("no way for a provider without auth_time")
	}
	s.status(s.post("adam", "/settings/update/install", "version", "1.2.0"), 400)
	s.recent = true
	s.status(s.post("adam", "/settings/update/install", "version", "1.2.0"), http.StatusSeeOther)
}

func TestUpdateBanner(t *testing.T) {
	s := newSettingsApp(t, false)
	banner := func(user string) string {
		t.Helper()
		body := s.status(s.get(user, "/memories"), 200)
		if i := strings.Index(body, `class="notice banner"`); i >= 0 {
			return body[i:]
		}
		return ""
	}
	if banner("adam") != "" {
		t.Error("banner without news")
	}
	s.helper(time.Minute, available)
	if !strings.Contains(banner("adam"), "1.2.0") {
		t.Error("no banner")
	}
	if banner("eva") != "" || banner("nina") != "" {
		t.Error("banner for someone else")
	}
	s.helper(time.Minute, `,"state":"idle","last":{"action":"update","version":"1.2.0","result":"failed","message":"","at":"2026-12-29T08:00:00Z"}`)
	if !strings.Contains(banner("adam"), "nepovedla") {
		t.Error("failure not announced")
	}
}

func TestParts(t *testing.T) {
	s := newSettingsApp(t, false)
	save := func(want int, kv ...string) string {
		t.Helper()
		return s.status(s.post("adam", "/settings/parts", kv...), want)
	}
	// Everything off: not in the menu, pages gone, data untouched.
	if err := s.dir.SaveHA("http://192.168.1.10:8123", haSecret); err != nil {
		t.Fatal(err)
	}
	if err := s.dir.SaveParts(domain.AllParts); err != nil {
		t.Fatal(err)
	}
	s.helper(time.Minute, `,"state":"idle"`)
	save(303)
	if p, found, err := s.dir.Parts(); err != nil || !found || p != (domain.Parts{}) {
		t.Fatal(p, found, err)
	}
	// Switching the company part off needs the helper.
	if on, found, _ := s.dir.HostCompany(); !found || on {
		t.Fatal("company not passed on", on, found)
	}
	if r := s.request(); r.Action != "parts" {
		t.Fatalf("%+v", r)
	}
	body := s.status(s.get("adam", "/settings"), 200)
	if strings.Contains(body, `href="/home"`) || strings.Contains(body, `href="/settings/home"`) {
		t.Error("switched off part still offered", body)
	}
	s.status(s.get("adam", "/home"), 404)
	s.status(s.get("adam", "/tasks/new?type=ha.propose_change"), 404)
	s.status(s.get("adam", "/tasks/new?type=code.propose_change"), 404)
	if w := s.get("adam", "/settings/home"); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/settings/parts" {
		t.Error(w.Code, w.Header())
	}
	if body = s.status(s.get("adam", "/tasks"), 200); strings.Contains(body, "code.propose_change") {
		t.Error("code tasks offered")
	}
	if h, err := s.dir.HA(); err != nil || !h.Connected() {
		t.Error("data lost", err)
	}
	// While one request waits, the company part cannot be changed again; the
	// rest can.
	save(400, "company", "1", "home", "1")
	save(303, "home", "1", "studio", "1")
	if body = s.status(s.get("adam", "/settings"), 200); !strings.Contains(body, `href="/home"`) {
		t.Error("part not back")
	}
	// Without the helper the company part stays as it is.
	s.helper(time.Hour, `,"state":"idle"`)
	s.raw(settings.RequestFile, "{}")
	if body = save(400, "company", "1"); !strings.Contains(body, "update-agent enable") {
		t.Error("no advice", body)
	}
	if on, _, _ := s.dir.HostCompany(); on {
		t.Fatal("changed without a helper")
	}
}

// The part enabled in the terminal shows as on and can be switched off here.
func TestPartsCompanyFromTheHost(t *testing.T) {
	s := newSettingsApp(t, false)
	if err := s.dir.SaveParts(domain.Parts{}); err != nil {
		t.Fatal(err)
	}
	s.helper(time.Minute, `,"state":"idle","company":true`)
	if body := s.status(s.get("adam", "/settings/parts"), 200); !strings.Contains(body, `name="company" value="1" checked`) {
		t.Fatal("shown as off", body)
	}
	s.status(s.post("adam", "/settings/parts"), http.StatusSeeOther)
	if on, found, _ := s.dir.HostCompany(); !found || on {
		t.Error("not asked to stop", on, found)
	}
	if r := s.request(); r.Action != "parts" {
		t.Errorf("%+v", r)
	}
}

// Who is at home is as telling as a lock; the address decides what "at home" means.
func TestSettingsWording(t *testing.T) {
	for id, want := range map[string]string{
		"person.adam": "kdo je doma", "device_tracker.telefon": "kdo je doma",
		"lock.vchod": "zabezpečený", "alarm_control_panel.dum": "zabezpečený", "camera.zahrada": "zabezpečený",
		"sensor.obyvak_teplota": "", "personal.x": "",
	} {
		got := sensitive(id)
		if (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%s: %q", id, got)
		}
	}
	for base, want := range map[string]bool{
		"http://127.0.0.1:8470": true, "http://localhost:8470": true, "http://[::1]:8470": true,
		"http://192.168.1.10:8470": false, "https://hub.home.arpa": false, "": false,
	} {
		if onlyThisComputer(base) != want {
			t.Error(base)
		}
	}
}

// Servers for AI are a part of their own, off until the owner switches them on.
func TestPartServersForAI(t *testing.T) {
	s := newSettingsApp(t, false)
	s.helper(time.Minute, `,"state":"idle"`)
	if body := s.status(s.get("adam", "/settings/parts"), 200); !strings.Contains(body, `name="mcp" value="1"`) {
		t.Fatal("not offered", body)
	}
	for _, want := range []bool{true, false} {
		kv := []string{"company", "0"}
		if want {
			kv = []string{"mcp", "1"}
		}
		if err := s.dir.SaveParts(domain.Parts{}); err != nil {
			t.Fatal(err)
		}
		s.status(s.post("adam", "/settings/parts", kv...), http.StatusSeeOther)
		if p, _, err := s.dir.Parts(); err != nil || p != (domain.Parts{MCP: want}) {
			t.Fatal(p, err)
		}
	}
}

// A confirmed update whose cleanup is still owed sends no reminders: it is a
// warning with what to do, never a success.
func TestUpdateWithCleanupOwedIsNotShownDone(t *testing.T) {
	s := newSettingsApp(t, false)
	last := `,"state":"idle","last":{"action":"update","version":"1.2.0","result":"ok","message":"Aktualizováno na 1.2.0.","at":"2026-12-29T08:00:00Z"}`
	s.helper(time.Minute, last+`,"cleanup":true`)
	body := s.status(s.get("adam", "/settings/update"), 200)
	if strings.Contains(body, "povedlo se") || !strings.Contains(body, "čeká na úklid") || !strings.Contains(body, "./hub start") {
		t.Error("pending cleanup shown as done", body)
	}
	if body = s.status(s.get("adam", "/memories"), 200); !strings.Contains(body, "./hub start") {
		t.Error("no banner")
	}
	// Also without a report of the helper's own, as after ./hub update by hand.
	s.helper(time.Minute, `,"state":"idle","cleanup":true`)
	if body = s.status(s.get("adam", "/settings/update"), 200); !strings.Contains(body, "./hub start") {
		t.Error("manual update", body)
	}
	s.helper(time.Minute, last+`,"cleanup":false`)
	body = s.status(s.get("adam", "/settings/update"), 200)
	if !strings.Contains(body, "povedlo se") || strings.Contains(body, "čeká na úklid") {
		t.Error("tidied up", body)
	}
}
