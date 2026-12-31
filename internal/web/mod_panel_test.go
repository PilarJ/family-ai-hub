package web

import (
	"context"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/identity"
	"familyhub/internal/lists"
	"familyhub/internal/modules"
	"familyhub/internal/settings"
	"familyhub/internal/tlsgen"
)

func init() {
	for _, p := range []string{"/settings/panel/accounts", "/settings/panel/{name}/publish", "/settings/panel/{name}/token"} {
		confirmedInline[p] = "TestPanelSettingsPage"
	}
	confirmedInline["/settings/panel/gate"] = "TestPanelGateSwitch"
	unconfirmed["/settings/panel/{name}/connections/{id}/revoke"] = "takes access away"
}

func TestPanelSettingsPage(t *testing.T) {
	a, w := moduleApp(t)
	body := a.status(a.get("adam", "/settings/panel"), http.StatusOK)
	has(t, body, "Nástěnka v Home Assistantu", "github.com/PilarJ/family-ai-hub-ha", "custom_components", "Panel")
	a.status(a.get("bara", "/settings/panel"), http.StatusForbidden)
	a.status(a.get("", "/settings/panel"), http.StatusSeeOther)
	panelName := w.IDs["panel"].Principal.Name

	// Nothing changes without the password.
	a.status(a.post("adam", "/settings/panel/"+panelName+"/publish", "module", domain.ModTodo), http.StatusOK)
	a.status(a.post("adam", "/settings/panel/"+panelName+"/token"), http.StatusOK)
	published := func() (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM publications`).Scan(&n))
		return n
	}
	if published() != 0 {
		t.Fatal("published without confirmation")
	}
	a.status(a.post("adam", "/settings/panel/"+panelName+"/publish", "module", domain.ModTodo, "password", ownerPass), http.StatusSeeOther)
	if published() != 1 {
		t.Fatal("not published")
	}
	a.status(a.post("adam", "/settings/panel/"+panelName+"/publish", "password", ownerPass), http.StatusSeeOther)
	if published() != 0 {
		t.Fatal("not taken back")
	}
	a.status(a.post("bara", "/settings/panel/"+panelName+"/publish", "module", domain.ModTodo, "password", ownerPass), http.StatusForbidden)
	// The account of a person is out of reach here.
	a.status(a.post("adam", "/settings/panel/bara/token", "password", ownerPass), http.StatusNotFound)
	// A foreign page cannot order a token.
	a.status(a.do("adam", http.MethodPost, "/settings/panel/"+panelName+"/token", nil, "Origin", "https://evil.example"), http.StatusForbidden)
}

// The gate is switched by the owner, with the password; the web only records the
// choice and asks the helper.
func TestPanelGateSwitch(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	f := newFake()
	f.users = w.IDs
	dir := settings.Dir(t.TempDir())
	cert := filepath.Join(t.TempDir(), "tls.crt")
	cfg := f.config()
	cfg.Accounts, cfg.Pool, cfg.Modules = identity.New(w.Pool), w.Pool, w.Runner
	cfg.Settings, cfg.PanelCertFile, cfg.HomeAdmin = dir, cert, &fakeHomeAdmin{}
	cfg.VerifyPassword = func(_ context.Context, _ *domain.Identity, password string) error {
		if password != ownerPass {
			return domain.ErrUnauthorized
		}
		return nil
	}
	cfg.ExternalSignIn = func(context.Context, *domain.Identity) (bool, bool, error) { return false, false, nil }
	a := serveApp(t, f, cfg)
	helper := func(panel string) {
		t.Helper()
		w.Must(os.MkdirAll(filepath.Join(string(dir), "host"), 0o700))
		// As after a run of the helper: what was asked for is carried out.
		r, err := dir.Request()
		w.Must(err)
		w.Must(os.WriteFile(filepath.Join(string(dir), settings.StatusFile), []byte(fmt.Sprintf(
			`{"helper_seen":%q,"state":"idle","request_id":%q%s}`, time.Now().UTC().Format(time.RFC3339), r.ID, panel)), 0o600))
	}
	page := func() string { return a.status(a.get("adam", "/settings/panel"), http.StatusOK) }

	has(t, page(), "Přístup z domácí sítě", "Zapnout přístup z domácí sítě", "portu 8474")
	// Without the helper nothing is switched on.
	a.status(a.post("adam", "/settings/panel/gate", "state", "on", "password", ownerPass), http.StatusBadRequest)
	helper("")
	a.status(a.post("adam", "/settings/panel/gate", "state", "on"), http.StatusOK) // asks for the password
	a.status(a.post("bara", "/settings/panel/gate", "state", "on", "password", ownerPass), http.StatusForbidden)
	a.status(a.post("adam", "/settings/panel/gate", "state", "maybe", "password", ownerPass), http.StatusBadRequest)
	if dir.PanelOn() {
		t.Fatal("switched on without confirmation")
	}
	a.status(a.post("adam", "/settings/panel/gate", "state", "on", "password", ownerPass), http.StatusSeeOther)
	if r, err := dir.Request(); err != nil || r.Action != settings.ActionPanel || !dir.PanelOn() {
		t.Fatal("not recorded", r, err)
	}
	// The parts page keeps the choice.
	w.Must(dir.SaveParts(domain.Parts{Home: true}))
	if !dir.PanelOn() {
		t.Fatal("parts took the choice away")
	}

	// What runs, where and with which certificate.
	der := []byte("certificate")
	w.Must(os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600))
	helper(`,"panel":{"address":"192.168.1.20","port":8474,"running":true,"problem":""}`)
	has(t, page(), "https://192.168.1.20:8474", tlsgen.FingerprintDER(der), "běží", "Vypnout přístup")
	helper(`,"panel":{"address":"203.0.113.7","port":8474,"running":false,"problem":"Port 8474 už používá jiný program."}`)
	body := page()
	has(t, body, "Port 8474 už používá jiný program.", "Zkusit znovu")
	if strings.Contains(body, "203.0.113.7") {
		t.Error("a public address offered as the home one")
	}

	// Off is saved also without the helper.
	w.Must(os.Remove(filepath.Join(string(dir), settings.StatusFile)))
	a.status(a.post("adam", "/settings/panel/gate", "state", "off", "password", ownerPass), http.StatusSeeOther)
	if dir.PanelOn() {
		t.Fatal("still on")
	}
}

// Z77: the gate runs, does not run, or nobody knows. Only a current report of
// the helper, with nothing waiting, says which; off is forbidden at once, the
// port may go later.
func TestPanelGateStates(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	f := newFake()
	f.users = w.IDs
	dir := settings.Dir(t.TempDir())
	cfg := f.config()
	cfg.Accounts, cfg.Pool, cfg.Modules = identity.New(w.Pool), w.Pool, w.Runner
	cfg.Settings, cfg.HomeAdmin = dir, &fakeHomeAdmin{}
	a := serveApp(t, f, cfg)
	w.Must(os.MkdirAll(filepath.Join(string(dir), "host"), 0o700))
	w.Must(os.MkdirAll(filepath.Join(string(dir), "shared"), 0o700))
	status := filepath.Join(string(dir), settings.StatusFile)
	request := filepath.Join(string(dir), settings.RequestFile)
	report := func(age time.Duration, panel string) string {
		return fmt.Sprintf(`{"helper_seen":%q,"state":"idle"%s}`, time.Now().Add(-age).UTC().Format(time.RFC3339), panel)
	}
	up := `,"panel":{"address":"192.168.1.20","port":8474,"running":true,"problem":""}`
	down := `,"panel":{"address":"192.168.1.20","port":8474,"running":false,"problem":"Obsazený port."}`

	const (
		runs     = ">běží<"
		notRuns  = "zapnutý, neběží"
		unknown  = "zapnutý, stav neznámý"
		off      = ">vypnutý<"
		banned   = "Přístup je zakázaný"
		byStatus = "./hub panel status"
		byOff    = "./hub panel off"
	)
	all := []string{runs, notRuns, unknown, off, banned, byStatus, byOff, "Zkusit znovu"}
	for _, c := range []struct {
		name    string
		chosen  *bool
		status  string // empty: no file
		waiting bool   // a request the helper has not taken up
		want    []string
	}{
		{"never chosen, no helper", nil, "", false, []string{off}},
		{"never chosen", nil, report(0, up), false, []string{off}},
		{"on and runs", new(true), report(0, up), false, []string{runs}},
		{"on and does not", new(true), report(0, down), false, []string{notRuns, "Zkusit znovu"}},
		{"on, no helper ever", new(true), "", false, []string{unknown, byStatus, byOff}},
		{"on, helper silent after it ran", new(true), report(time.Hour, up), false, []string{unknown, byStatus, byOff}},
		{"on, helper silent after a failure", new(true), report(time.Hour, down), false, []string{unknown, byStatus, byOff}},
		{"on, helper says nothing of the gate", new(true), report(0, ""), false, []string{unknown, byStatus}},
		{"on, unreadable report", new(true), "{", false, []string{unknown, byStatus, byOff}},
		{"on, waiting for the helper", new(true), report(time.Minute, down), true, []string{unknown}},
		{"off and gone", new(false), report(0, down), false, []string{off}},
		{"off, still there", new(false), report(0, up), false, []string{off, banned, byOff}},
		{"off, no helper", new(false), "", false, []string{off, banned, byStatus, byOff}},
		{"off, helper silent", new(false), report(time.Hour, down), false, []string{off, banned, byStatus, byOff}},
		{"off, waiting for the helper", new(false), report(time.Minute, down), true, []string{off, banned, byOff}},
	} {
		_ = os.Remove(status)
		_ = os.Remove(request)
		_ = os.Remove(filepath.Join(string(dir), settings.PartsFile))
		if c.chosen != nil {
			w.Must(dir.SavePanel(*c.chosen))
			// The page of parts keeps the choice, also the one to have it off.
			w.Must(dir.SaveParts(domain.Parts{Home: true}))
		}
		if c.status != "" {
			w.Must(os.WriteFile(status, []byte(c.status), 0o600))
		}
		if c.waiting {
			_, err := dir.SaveRequest(settings.ActionPanel, "", time.Now())
			w.Must(err)
		}
		body := a.status(a.get("adam", "/settings/panel"), http.StatusOK)
		for _, s := range all {
			if got, want := strings.Contains(body, s), slices.Contains(c.want, s); got != want {
				t.Errorf("%s: %q on the page: %v", c.name, s, got)
			}
		}
	}
}

// A published module that is switched off says so, also beside its single
// lists and calendars: the entity in Home Assistant is unavailable then.
func TestPanelPublicationOfAModuleSwitchedOff(t *testing.T) {
	a, w := moduleApp(t)
	famtest.Do[lists.Summary](w, "adam", "list_create", map[string]any{"name": "Nákupy", "space": "family"})
	famtest.Do[calendar.Calendar](w, "adam", "calendar_create", map[string]any{"name": "Kroužky", "space": "family"})
	page := func() string { return a.status(a.get("adam", "/settings/panel"), http.StatusOK) }
	if strings.Contains(page(), "modul je vypnutý") {
		t.Fatal("everything is on")
	}
	w.Must(w.Runner.SetModule(t.Context(), w.IDs["adam"], domain.ModLists, false))
	w.Must(w.Runner.SetModule(t.Context(), w.IDs["adam"], domain.ModCalendar, false))
	body := page()
	for _, line := range []string{`value="` + domain.ModLists + `"`, `value="` + domain.ModLists + `:`,
		`value="` + domain.ModCalendar + `"`, `value="` + domain.ModCalendar + `:`} {
		i := strings.Index(body, line)
		if i < 0 {
			t.Fatalf("no choice %s", line)
		}
		label, _, _ := strings.Cut(body[i:], "</label>")
		if !strings.Contains(label, "modul je vypnutý") {
			t.Errorf("%s: %q", line, label)
		}
	}
}
