package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/settings"
	"familyhub/internal/tunnel"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	haSecret     = "eyJha.SECRET-HA-TOKEN"
	tunnelSecret = "eyJSECRETTUNNELTOKEN0123456789012345678901234567890"
	ownerPass    = "velmi-tajne-heslo-42"
)

type fakeHomeAdmin struct {
	store   settings.Dir // what the adapter keeps; the web never reads it
	down    bool
	unsync  bool
	result  string
	tests   []string
	catalog []home.CatalogEntry
	err     error
}

func (f *fakeHomeAdmin) Test(_ context.Context, url, token string) (string, error) {
	f.tests = append(f.tests, url+" "+token)
	return f.result, f.err
}
func (f *fakeHomeAdmin) Connection(context.Context) (home.Connection, error) {
	if f.down {
		return home.Connection{}, errors.New("adapter down")
	}
	h, err := f.store.HA()
	return home.Connection{URL: h.URL, Connected: h.Connected(), Broken: err != nil}, nil
}
func (f *fakeHomeAdmin) Connect(_ context.Context, url, token string) (home.SaveResult, error) {
	if f.down || f.err != nil {
		return home.SaveResult{}, errors.New("adapter down")
	}
	if token == "" {
		h, _ := f.store.HA()
		if h.URL != url {
			return home.SaveResult{Result: home.TestTokenNeeded}, nil
		}
		token = h.Token
	}
	if f.result != home.TestOK {
		return home.SaveResult{Result: f.result}, nil
	}
	return home.SaveResult{Result: home.TestOK, Unsynced: f.unsync}, f.store.SaveHA(url, token)
}
func (f *fakeHomeAdmin) Disconnect(context.Context) (home.SaveResult, error) {
	if f.down {
		return home.SaveResult{}, errors.New("adapter down")
	}
	return home.SaveResult{Result: home.TestOK, Unsynced: f.unsync}, f.store.RemoveHA()
}
func (f *fakeHomeAdmin) Catalog(context.Context) ([]home.CatalogEntry, error) {
	return f.catalog, f.err
}

type auditLog struct{ entries []string }

func (a *auditLog) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	var parts []string
	for _, v := range args {
		if p, ok := v.(*string); ok && p != nil {
			v = *p
		}
		parts = append(parts, fmt.Sprint(v))
	}
	a.entries = append(a.entries, strings.Join(parts, " "))
	return pgconn.CommandTag{}, nil
}
func (*auditLog) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("not used")
}

type settingsApp struct {
	*app
	dir        settings.Dir
	ha         *fakeHomeAdmin
	audit      *auditLog
	logs       *bytes.Buffer
	statusFile string
	checked    []string
	checkFn    error
	// How the signed-in person confirms sensitive steps.
	external, recent bool
}

func newSettingsApp(t *testing.T, demo bool) *settingsApp {
	f := newFake()
	s := &settingsApp{dir: settings.Dir(t.TempDir()), ha: &fakeHomeAdmin{result: home.TestOK, catalog: []home.CatalogEntry{
		{ID: "sensor.battery_soc", Name: "Nabití baterie", Unit: "%", State: "81"},
		{ID: "lock.front_door", Name: "Vchodové dveře", State: "locked"},
		{ID: "camera.garden", Name: "Zahrada", State: "idle"},
		{ID: "sensor.kitchen_temperature", Name: "Teplota v kuchyni", Unit: "°C", State: "21.5"},
	}}, audit: &auditLog{}, logs: &bytes.Buffer{}, statusFile: filepath.Join(t.TempDir(), "status.json")}
	s.ha.store = s.dir
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(s.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	cfg := f.config()
	cfg.Demo, cfg.Pool, cfg.Settings, cfg.HomeAdmin = demo, s.audit, s.dir, s.ha
	cfg.BaseURL, cfg.TunnelStatusFile = "http://127.0.0.1:8470", s.statusFile
	cfg.VerifyPassword = func(_ context.Context, id *domain.Identity, password string) error {
		if id.Principal.Name != "adam" || password != ownerPass {
			return domain.ErrUnauthorized
		}
		return nil
	}
	cfg.ExternalSignIn = func(context.Context, *domain.Identity) (bool, bool, error) {
		return s.external, s.recent, nil
	}
	cfg.Parts = func(context.Context) domain.Parts {
		if p, found, _ := s.dir.Parts(); found {
			return p
		}
		return domain.AllParts
	}
	cfg.CheckPublic = func(_ context.Context, publicURL string) error {
		s.checked = append(s.checked, publicURL)
		return s.checkFn
	}
	mux := http.NewServeMux()
	New(cfg).Routes(mux)
	s.app = &app{t, f, mux}
	return s
}

// noSecrets fails when a token or the password shows up where it must not.
func (s *settingsApp) noSecrets(bodies ...string) {
	s.t.Helper()
	all := append(bodies, s.logs.String(), strings.Join(s.audit.entries, "\n"))
	for _, b := range all {
		for _, secret := range []string{haSecret, tunnelSecret, ownerPass} {
			if strings.Contains(b, secret) {
				s.t.Errorf("secret %q leaked: %.300s", secret, b)
			}
		}
	}
}

// files lists what was written, in the subdirectories.
func (s *settingsApp) files() string {
	s.t.Helper()
	names, err := filepath.Glob(filepath.Join(string(s.dir), "*", "*"))
	if err != nil {
		s.t.Fatal(err)
	}
	for i := range names {
		names[i], _ = filepath.Rel(string(s.dir), names[i])
	}
	return strings.Join(names, " ")
}

var settingsPages = []string{"/settings", "/settings/home", "/settings/home/entities", "/settings/remote",
	"/settings/update", "/settings/parts"}
var settingsActions = []string{"/settings/home", "/settings/home/disconnect", "/settings/home/entities",
	"/settings/remote", "/settings/remote/token", "/settings/remote/disable",
	"/settings/update/window", "/settings/update/check", "/settings/update/install", "/settings/parts"}

func everything() []string {
	return []string{"url", "http://192.168.1.10:8123", "token", haSecret, "action", "save", "sure", "1",
		"public_url", "https://hub.example.cz", "password", ownerPass,
		"row", "0", "id_0", "sensor.battery_soc", "include_0", "1", "alias_0", "baterie"}
}

func TestSettingsAreTheOwnersOnly(t *testing.T) {
	s := newSettingsApp(t, false)
	for _, user := range []string{"eva", "nina", "kuchyn", "pat"} {
		for _, p := range settingsPages {
			s.status(s.get(user, p), http.StatusForbidden)
		}
		for _, p := range settingsActions {
			s.status(s.post(user, p, everything()...), http.StatusForbidden)
		}
	}
	for _, p := range settingsActions {
		s.status(s.post("", p, everything()...), http.StatusSeeOther)
		for _, h := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Origin", "https://evil.example"}} {
			form := url.Values{}
			for i, kv := 0, everything(); i+1 < len(kv); i += 2 {
				form.Add(kv[i], kv[i+1])
			}
			s.status(s.do("adam", http.MethodPost, p, strings.NewReader(form.Encode()), h...), http.StatusForbidden)
		}
	}
	if s.files() != "" || len(s.ha.tests) != 0 || len(s.audit.entries) != 0 {
		t.Fatalf("refused requests did something: %q %v %v", s.files(), s.ha.tests, s.audit.entries)
	}
	if body := s.status(s.get("eva", "/memories"), http.StatusOK); strings.Contains(body, `href="/settings"`) {
		t.Error("menu offers settings to someone else")
	}
	if body := s.status(s.get("adam", "/settings"), http.StatusOK); !strings.Contains(body, `href="/settings"`) {
		t.Error("menu lacks settings")
	}
	// Without a settings directory the pages do not exist.
	plain := newApp(t)
	plain.status(plain.get("adam", "/settings"), http.StatusNotFound)
}

func TestHomeAssistantConnection(t *testing.T) {
	s := newSettingsApp(t, false)
	var bodies []string
	page := func(want int, path string, kv ...string) string {
		t.Helper()
		var body string
		if kv == nil {
			body = s.status(s.get("adam", path), want)
		} else {
			body = s.status(s.post("adam", path, kv...), want)
		}
		bodies = append(bodies, body)
		return body
	}
	page(200, "/settings/home")
	// Testing saves nothing.
	page(200, "/settings/home", "url", "http://192.168.1.10:8123", "token", haSecret+"\n", "action", "test")
	if s.files() != "" || s.ha.tests[0] != "http://192.168.1.10:8123 "+haSecret {
		t.Fatal(s.files(), len(s.ha.tests))
	}
	// A failing connection is not saved.
	s.ha.result = home.TestUnauthorized
	if body := page(400, "/settings/home", "url", "http://192.168.1.10:8123", "token", haSecret, "action", "save"); !strings.Contains(body, "odmítl") {
		t.Error("no reason shown")
	}
	s.ha.result, s.ha.err = home.TestOK, errors.New("adapter down")
	page(400, "/settings/home", "url", "http://192.168.1.10:8123", "token", haSecret, "action", "save")
	s.ha.err = nil
	for _, bad := range []string{"", "file:///etc/passwd", "192.168.1.10:8123", "http://u:p@ha"} {
		page(400, "/settings/home", "url", bad, "token", haSecret, "action", "save")
	}
	if s.files() != "" {
		t.Fatal("saved after a failure: " + s.files())
	}
	s.status(s.post("adam", "/settings/home", "url", "http://192.168.1.10:8123/", "token", haSecret, "password", ownerPass, "action", "save"), http.StatusSeeOther)
	if h, err := s.dir.HA(); err != nil || h.Token != haSecret || h.URL != "http://192.168.1.10:8123" {
		t.Fatal("not saved", err)
	}
	if body := page(200, "/settings/home"); !strings.Contains(body, "uložen") {
		t.Error("saved token not mentioned")
	}
	// The stored token never follows a changed address.
	tests := len(s.ha.tests)
	page(400, "/settings/home", "url", "http://elsewhere.example:8123", "token", "", "action", "save")
	page(400, "/settings/home", "url", "http://elsewhere.example:8123", "token", "", "action", "test")
	if len(s.ha.tests) != tests {
		t.Fatal("stored token sent to another address")
	}
	s.status(s.post("adam", "/settings/home", "url", "http://192.168.1.10:8123", "token", "", "action", "save"), http.StatusSeeOther)

	// A broken file is reported.
	if err := os.MkdirAll(filepath.Join(string(s.dir), "ha"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(s.dir), settings.HAFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if body := page(200, "/settings"); !strings.Contains(body, "poškozené") {
		t.Error("broken file not reported")
	}
	page(400, "/settings/home/disconnect", "x", "1")
	s.status(s.post("adam", "/settings/home/disconnect", "sure", "1"), http.StatusSeeOther)
	if s.files() != "" {
		t.Fatal("left: " + s.files())
	}
	if len(s.audit.entries) != 3 {
		t.Fatalf("audit %v", s.audit.entries)
	}
	s.noSecrets(bodies...)
}

func TestEntityPicker(t *testing.T) {
	s := newSettingsApp(t, false)
	if body := s.status(s.get("adam", "/settings/home/entities"), 200); !strings.Contains(body, "není připojen") {
		t.Error("no hint without a connection")
	}
	if err := s.dir.SaveHA("http://192.168.1.10:8123", haSecret); err != nil {
		t.Fatal(err)
	}
	// An entry from an older installation: two aliases, a unit, one gone entity.
	old := []home.Entity{
		{Alias: "baterie", EntityID: "sensor.battery_soc", Label: "Baterie", Unit: "procent", StaleAfter: home.Duration(15 * time.Minute)},
		{Alias: "stare", EntityID: "sensor.gone", Label: "Zrušené čidlo", VoiceAllowed: true},
	}
	if err := s.dir.SaveEntities(old); err != nil {
		t.Fatal(err)
	}
	body := s.status(s.get("adam", "/settings/home/entities"), 200)
	for _, want := range []string{"citlivé", "v Home Assistantu teď není", `value="vchodove_dvere"`, `value="teplota_v_kuchyni"`, `value="15m" selected`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	if n := strings.Count(body, `value="1" checked`); n != 3 { // two selected, one voice
		t.Errorf("%d boxes checked", n)
	}
	if body = s.status(s.get("adam", "/settings/home/entities?q=vchodove"), 200); !strings.Contains(body, "lock.front_door") || strings.Contains(body, "sensor.battery_soc") {
		t.Error("search")
	}

	// Saving one screen keeps what was not on it.
	s.status(s.post("adam", "/settings/home/entities", "version", entitiesVersion(old),
		"row", "0", "id_0", "sensor.kitchen_temperature", "orig_0", "", "include_0", "1", "alias_0", "", "label_0", "Kuchyň",
		"row", "1", "id_1", "sensor.battery_soc", "orig_1", "baterie", "include_1", "1", "alias_1", "baterie", "label_1", "Nabití", "stale_1", "1h"), http.StatusSeeOther)
	list, err := s.dir.Entities()
	if err != nil {
		t.Fatal(err)
	}
	want := []home.Entity{
		{Alias: "baterie", EntityID: "sensor.battery_soc", Label: "Nabití", Unit: "procent", StaleAfter: home.Duration(time.Hour)},
		old[1],
		{Alias: "kuchyn", EntityID: "sensor.kitchen_temperature", Label: "Kuchyň"},
	}
	if !slices.Equal(list, want) {
		t.Fatalf("%+v", list)
	}
	for _, bad := range [][]string{
		{"row", "0", "id_0", "lock.front_door", "include_0", "1", "alias_0", "baterie", "label_0", "Dveře"},
		{"row", "0", "id_0", "lock.front_door", "include_0", "1", "alias_0", "Dveře!", "label_0", "Dveře"},
		{"row", "0", "id_0", "../../x", "include_0", "1", "alias_0", "x", "label_0", "x"},
	} {
		s.status(s.post("adam", "/settings/home/entities", append(bad, "version", entitiesVersion(want))...), http.StatusBadRequest)
	}
	// Unticking removes.
	s.status(s.post("adam", "/settings/home/entities", "version", entitiesVersion(want), "row", "0", "id_0", "sensor.gone", "orig_0", "stare"), http.StatusSeeOther)
	if list, _ = s.dir.Entities(); len(list) != 2 {
		t.Fatalf("%+v", list)
	}
	s.noSecrets(body)
}

func TestRemoteAccess(t *testing.T) {
	s := newSettingsApp(t, false)
	var bodies []string
	try := func(want int, path string, kv ...string) string {
		t.Helper()
		body := s.status(s.post("adam", path, kv...), want)
		bodies = append(bodies, body)
		return body
	}
	body := s.status(s.get("adam", "/settings/remote"), 200)
	if !strings.Contains(body, "http://hub:8081") || !strings.Contains(body, "celého internetu") {
		t.Error("instructions or warning missing")
	}
	good := []string{"public_url", "https://hub.example.cz", "token", "cloudflared service install " + tunnelSecret, "password", ownerPass, "sure", "1"}
	with := func(name, value string) []string {
		out := slices.Clone(good)
		out[slices.Index(out, name)+1] = value
		return out
	}
	for _, kv := range [][]string{with("password", "spatne-heslo-123"), with("password", ""), with("sure", ""),
		with("public_url", "http://hub.example.cz"), with("public_url", "https://hub.example.cz/x"),
		with("token", ""), with("token", "nonsense")} {
		try(400, "/settings/remote", kv...)
	}
	s.checkFn = errors.New("OAuth metadata neukazují")
	try(400, "/settings/remote", good...)
	s.checkFn = nil
	if s.files() != "" {
		t.Fatal("enabled after a failure: " + s.files())
	}
	try(400, "/settings/remote/token", "token", tunnelSecret, "password", ownerPass) // not enabled

	s.status(s.post("adam", "/settings/remote", good...), http.StatusSeeOther)
	tn, err := s.dir.Tunnel()
	token, _ := s.dir.TunnelToken()
	if err != nil || !tn.Enabled || tn.PublicURL != "https://hub.example.cz" || token != tunnelSecret {
		t.Fatalf("%+v %v", tn, err)
	}
	if !slices.Contains(s.checked, "https://hub.example.cz") {
		t.Fatal("not checked before saving")
	}
	_ = os.WriteFile(s.statusFile, []byte(fmt.Sprintf(`{"state":%q,"at":%q}`, tunnel.Connected, time.Now().Format(time.RFC3339))), 0o600)
	body = s.status(s.get("adam", "/settings/remote"), 200)
	bodies = append(bodies, body)
	for _, want := range []string{"připojeno", "https://hub.example.cz/mcp", "Vypnout"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}

	other := strings.Repeat("eyJnew", 10)
	try(400, "/settings/remote/token", "token", other, "password", "spatne-heslo-123")
	s.status(s.post("adam", "/settings/remote/token", "token", other, "password", ownerPass), http.StatusSeeOther)
	if token, _ = s.dir.TunnelToken(); token != other {
		t.Fatal("token not replaced")
	}
	s.status(s.post("adam", "/settings/remote/disable"), http.StatusSeeOther)
	tn, _ = s.dir.Tunnel()
	if token, _ = s.dir.TunnelToken(); tn.Enabled || token != "" || tn.PublicURL != "https://hub.example.cz" {
		t.Fatalf("not disabled: %+v", tn)
	}
	if len(s.audit.entries) != 3 {
		t.Fatalf("audit %v", s.audit.entries)
	}
	s.noSecrets(bodies...)
}

func TestDemoNeverExposed(t *testing.T) {
	s := newSettingsApp(t, true)
	body := s.status(s.get("adam", "/settings/remote"), 200)
	if !strings.Contains(body, "demo") || strings.Contains(body, `action="/settings/remote"`) {
		t.Error("demo offers to enable")
	}
	for _, p := range []string{"/settings/remote", "/settings/remote/token"} {
		s.status(s.post("adam", p, "public_url", "https://hub.example.cz", "token", tunnelSecret, "password", ownerPass, "sure", "1"), http.StatusForbidden)
	}
	if s.files() != "" {
		t.Fatal("demo wrote " + s.files())
	}
}

func TestTokenPageShowsCommands(t *testing.T) {
	s := newSettingsApp(t, false)
	body := s.status(s.post("adam", "/connections/token", "name", "Mac", "password", ownerPass), 200)
	if !strings.Contains(body, "claude mcp add --transport http --scope user family-hub http://127.0.0.1:8470/mcp") ||
		!strings.Contains(body, "Bearer fhp_shown_once") {
		t.Error("commands missing")
	}
}

// An owner who signs in only through the external provider has no password to
// repeat: a sign-in of the last minutes stands in for it.
func TestRemoteAccessExternalOwner(t *testing.T) {
	s := newSettingsApp(t, false)
	s.external = true
	form := []string{"public_url", "https://hub.example.cz", "token", tunnelSecret, "sure", "1"}
	const again = "/oauth/oidc/start?reauth=1&amp;return_to=/settings/remote%3Freauth%3D1"
	body := s.status(s.get("adam", "/settings/remote"), 200)
	if !strings.Contains(body, again) || strings.Contains(body, `type="password" autocomplete="current-password"`) {
		t.Error("no offer to sign in again, or a password field")
	}
	// A password, even the right one, is no substitute.
	s.status(s.post("adam", "/settings/remote", append([]string{"password", ownerPass}, form...)...), http.StatusBadRequest)
	if s.files() != "" {
		t.Fatal("enabled with an old session: " + s.files())
	}
	// Back from the provider and still not recent: say why and what to do.
	if back := s.status(s.get("adam", "/settings/remote?reauth=1"), 200); !strings.Contains(back, "nepotvrdil") || !strings.Contains(back, "./hub tunnel enable") {
		t.Error("no explanation for a provider without auth_time")
	}
	if strings.Contains(body, "nepotvrdil") {
		t.Error("explanation before any attempt")
	}
	s.recent = true
	if body = s.status(s.get("adam", "/settings/remote?reauth=1"), 200); strings.Contains(body, again) {
		t.Error("asks to sign in again after a fresh sign-in")
	}
	s.status(s.post("adam", "/settings/remote", form...), http.StatusSeeOther)
	s.recent = false
	s.status(s.post("adam", "/settings/remote/token", "token", tunnelSecret), http.StatusBadRequest)
	s.recent = true
	s.status(s.post("adam", "/settings/remote/token", "token", tunnelSecret), http.StatusSeeOther)
}

func TestHomeAssistantChangeIsConfirmed(t *testing.T) {
	s := newSettingsApp(t, false)
	save := func(want int, address, token, password string) string {
		t.Helper()
		return s.status(s.post("adam", "/settings/home", "url", address, "token", token, "password", password, "action", "save"), want)
	}
	const first, second = "http://192.168.1.10:8123", "http://192.168.1.11:8123"
	if body := s.status(s.get("adam", "/settings/home"), http.StatusOK); !strings.Contains(body, `name="password"`) {
		t.Fatal("no password field")
	}
	for _, guess := range []string{"", "spatne-heslo-123"} {
		body := save(http.StatusBadRequest, first, haSecret, guess)
		if strings.Contains(body, haSecret) {
			t.Fatal("token in the page")
		}
	}
	if h, _ := s.dir.HA(); h.Connected() {
		t.Fatal("saved without confirmation")
	}
	save(http.StatusSeeOther, first, haSecret, ownerPass)
	// Nothing changes, nothing to confirm.
	save(http.StatusSeeOther, first, "", "")
	// The web does not know the stored token, so a pasted one is always confirmed.
	save(http.StatusBadRequest, first, haSecret, "")
	save(http.StatusSeeOther, first, haSecret, ownerPass)
	save(http.StatusBadRequest, first, "jiny-token", "")
	save(http.StatusBadRequest, second, haSecret, "")
	if h, _ := s.dir.HA(); h.URL != first || h.Token != haSecret {
		t.Fatal("changed without confirmation", h.URL)
	}
	// Testing changes nothing and asks nothing.
	s.status(s.post("adam", "/settings/home", "url", second, "token", haSecret, "action", "test"), http.StatusOK)
	// The list of readable items is not a sign-in secret.
	s.status(s.post("adam", "/settings/home/entities", "row", "0", "id_0", "sensor.battery_soc", "include_0", "1",
		"alias_0", "baterie", "version", entitiesVersion(nil)), http.StatusSeeOther)
	save(http.StatusSeeOther, second, haSecret, ownerPass)
}

// The api container has no settings/ha at all: what the pages say and do about
// Home Assistant comes from the adapter alone.
func TestHomeAssistantIsKeptByTheAdapter(t *testing.T) {
	s := newSettingsApp(t, false)
	s.ha.store = settings.Dir(t.TempDir()) // the adapter's own
	const address = "http://192.168.1.10:8123"
	s.status(s.post("adam", "/settings/home", "url", address, "token", haSecret, "password", ownerPass, "action", "save"), http.StatusSeeOther)
	if s.files() != "" {
		t.Fatal("the web wrote the connection itself: " + s.files())
	}
	for _, page := range []string{"/settings", "/settings/home"} {
		if body := s.status(s.get("adam", page), 200); !strings.Contains(body, address) {
			t.Error(page, "does not show the connection the adapter keeps")
		}
	}
	// Another address needs the token again, also when the stored one is unknown here.
	body := s.status(s.post("adam", "/settings/home", "url", "http://elsewhere.example:8123", "action", "save", "password", ownerPass), 400)
	if !strings.Contains(body, "vložte token znovu") || len(s.ha.tests) != 1 {
		t.Error("the changed address was tried without a token")
	}

	s.ha.unsync = true
	w := s.post("adam", "/settings/home", "url", address, "token", haSecret, "password", ownerPass, "action", "save")
	s.status(w, http.StatusSeeOther)
	if to := w.Header().Get("Location"); to != "/settings/home?msg=ha_saved_unsynced" {
		t.Fatal("a change in force with a stale copy reported as", to)
	}
	if body := s.status(s.get("adam", "/settings/home?msg=ha_saved_unsynced"), 200); !strings.Contains(body, "kopii tokenu") {
		t.Error("the problem of the copy is not said")
	}

	audited := len(s.audit.entries)
	s.ha.down = true
	if body := s.status(s.get("adam", "/settings/home"), 200); !strings.Contains(body, "neodpovídá") {
		t.Error("the page does not say the adapter is down")
	}
	for path, form := range map[string][]string{
		"/settings/home":            {"url", address, "token", haSecret, "password", ownerPass, "action", "save"},
		"/settings/home/disconnect": {"sure", "1"},
	} {
		if body := s.status(s.post("adam", path, form...), 400); !strings.Contains(body, "Nic se nezměnilo") {
			t.Error(path, "does not say that nothing changed")
		}
	}
	if h, err := s.ha.store.HA(); err != nil || !h.Connected() || len(s.audit.entries) != audited {
		t.Fatal("something changed while the adapter was down", err)
	}
	s.noSecrets()
}

// The page says what the bridge can read and never guesses a missing name.
func TestHomeAssistantDiagnostics(t *testing.T) {
	s := newSettingsApp(t, false)
	s.status(s.post("adam", "/settings/home", "url", "http://192.168.1.10:8123", "token", haSecret, "password", ownerPass, "action", "save"), http.StatusSeeOther)
	body := s.status(s.get("adam", "/settings/home"), http.StatusOK)
	has(t, body, "Seznam čtených položek je prázdný")
	if err := s.dir.SaveEntities([]home.Entity{
		{Alias: "baterie", EntityID: "sensor.battery_soc", Label: "Baterie"},
		{Alias: "tachometr", EntityID: "sensor.battery_so", Label: "Tachometr"},
	}); err != nil {
		t.Fatal(err)
	}
	body = s.status(s.get("adam", "/settings/home"), http.StatusOK)
	has(t, body, "dostupná", "81 %", "v Home Assistantu není")
	lacks(t, body, haSecret, "prázdný")
}
