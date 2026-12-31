package web

// Where a person decides, every hidden character is spelled out.

import (
	"context"
	"fmt"
	"html"

	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/apps"
	"familyhub/internal/domain"
	"familyhub/internal/settings"
)

const (
	veiled     = "x\u00a0\u202f\u200d\ufe0f"
	spelledOut = "x[U+00A0][U+202F][U+200D][U+FE0F]"
)

func strict(t *testing.T, path, page string, times int) {
	t.Helper()
	page = html.UnescapeString(page)
	// Form fields carry the text as it is; what is read is what matters.
	if i := strings.Index(page, "<textarea"); i >= 0 {
		page = page[:i] + page[strings.LastIndex(page, "</textarea>"):]
	}
	if n := strings.Count(page, spelledOut); n < times || strings.Contains(page, veiled) {
		t.Errorf("%s: spelled %d times, want %d; raw %v", path, n, times, strings.Contains(page, veiled))
	}
}

func TestDecisionPagesSpellOutEveryHiddenCharacter(t *testing.T) {
	a := newApp(t)
	p := a.f.proposal
	p.Diff = "--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+" + veiled + "\n"
	p.Summary = veiled
	p.Files[0].Path = veiled
	p.Validation.Checks = []domain.Check{{Name: veiled, OK: true, Detail: veiled}}
	boiler := a.f.tasks["t-boiler"]
	boiler.Instruction = veiled
	boiler.Result.Summary = veiled
	boiler.Result.Tests.Command, boiler.Result.Tests.Output = veiled, veiled
	for id, m := range a.f.memories {
		if id == "m-idea" || id == "m-trip" {
			m.Text = veiled
			a.f.memories[id] = m
		}
	}
	for path, times := range map[string]int{"/approve/tok-1": 6, "/tasks/t-boiler": 5, "/memories/m-idea": 1,
		"/memories/m-trip/delete": 1} {
		strict(t, path, a.status(a.get("adam", path), http.StatusOK), times)
	}
}

func TestMCPSwitchingThePartOffCancelsWaitingOrders(t *testing.T) {
	h := newMCPHub(t)
	path, hash := h.order()
	h.helper()
	h.to(h.post("adam", "/settings/parts"))
	h.helper()
	h.to(h.post("adam", "/settings/parts", "mcp", "1"))
	h.status(h.post("adam", path+"/confirm", "hash", hash), http.StatusConflict)
	var state string
	if err := h.pool.QueryRow(context.Background(), `SELECT state FROM mcp_confirmations`).Scan(&state); err != nil || state != "canceled" || h.orders.Load() != 0 {
		t.Error(state, err, h.orders.Load())
	}
}

func TestMCPAnotherAppsSecretsAreAWarningNotAFailure(t *testing.T) {
	h := newMCPHub(t)
	form := func(slug, name string) []string {
		return []string{"name", name, "slug", slug, "kind", "npm", "reference", slug + "@1.0.0", "memory", "256M", "cpus", "0.5",
			"secret_name", "TOKEN", "secret_value", "tajne", "understand", "1"}
	}
	bPath, _, _ := strings.Cut(h.to(h.sure("adam", "/settings/mcp/app", form("broken", "Rozbitá")...)), "?")
	h.exec(`UPDATE mcp_apps SET sealed=decode(repeat('00',40),'hex')`)
	to := h.to(h.sure("adam", "/settings/mcp/app", form("good", "Dobrá")...))
	if !strings.HasSuffix(to, "?msg=mcp_app_added") {
		t.Fatal(to)
	}
	aPath, _, _ := strings.Cut(to, "?")
	has(t, h.page("adam", to), "Aplikace se instaluje", "nejde přečíst", "Rozbitá", bPath+"/app")
	has(t, h.page("adam", "/settings/mcp"), "nejde přečíst", "Rozbitá")
	h.to(h.sure("adam", aPath+"/app", form("good", "Dobrá")...))
	h.to(h.post("adam", aPath+"/enabled", "enabled", "0"))
	// The broken one asks for every value again.
	edit := h.page("adam", bPath+"/app")
	has(t, edit, "nejde přečíst", `value="TOKEN"`)
	lacks(t, edit, "uložená; prázdné ji ponechá")
	h.to(h.sure("adam", bPath+"/app", form("broken", "Rozbitá")...))
	lacks(t, h.page("adam", aPath), "nejde přečíst")
}

func TestMCPAnUnreadableClientCanBeEnteredAgain(t *testing.T) {
	h := newMCPHub(t)
	to := h.to(h.sure("adam", "/settings/mcp/add", "slug", "shop", "name", "Shop", "url", h.url, "allow_private", "1",
		"auth", "oauth", "account_mode", "household", "client_id", "mine", "client_secret", "old"))
	path, _, _ := strings.Cut(to, "?")
	lacks(t, h.page("adam", path), "nejde přečíst")
	h.exec(`UPDATE mcp_servers SET client_sealed=decode(repeat('00',40),'hex')`)
	has(t, h.page("adam", path), "nejde přečíst", `name="client_id"`, `name="client_secret"`)
	h.status(h.post("adam", path+"/client", "client_id", "mine2", "client_secret", "velmi-tajne"), http.StatusBadRequest)
	h.to(h.sure("adam", path+"/client", "client_id", "mine2", "client_secret", "velmi-tajne"))
	page := h.page("adam", path)
	lacks(t, page, "nejde přečíst", "velmi-tajne")
	has(t, page, "zatím není vázaný")
	h.exec(`UPDATE mcp_servers SET client_issuer='https://login.example.test/tenant'`)
	page = h.page("adam", path)
	has(t, page, "vázaný na přihlašovací server", "https://login.example.test/tenant")
	lacks(t, page, "zatím není vázaný")
	// After the Hub registered itself anew, or with a record nobody can read,
	// there is no client of the owner to be bound.
	h.exec(`UPDATE mcp_servers SET client_sealed=decode(repeat('00',40),'hex')`)
	page = h.page("adam", path)
	has(t, page, "bude platit jen pro přihlašovací server", "https://login.example.test/tenant")
	lacks(t, page, "Vlastní klient je vázaný")
}

func TestMCPAnUnreadablePartsFileCanBeRepaired(t *testing.T) {
	for _, on := range [][]string{{"mcp", "1"}, nil} {
		h := newMCPHub(t)
		h.helper()
		h.to(h.post("adam", "/settings/parts", "mcp", "1"))
		h.order()
		file := filepath.Join(h.settings, settings.PartsFile)
		if err := os.WriteFile(file, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.helper() // done with the first request
		h.to(h.post("adam", "/settings/parts", on...))
		if parts, _, err := settings.Dir(h.settings).Parts(); err != nil || parts.MCP != (on != nil) {
			t.Error("not saved", parts, err)
		}
		var waiting int
		if err := h.pool.QueryRow(context.Background(), `SELECT count(*) FROM mcp_confirmations WHERE state='waiting'`).Scan(&waiting); err != nil || waiting != 0 {
			t.Error(waiting, err)
		}
	}
}

func TestMCPAFailedRevocationIsOnThePages(t *testing.T) {
	h := newMCPHub(t)
	const notice = "přístup zrušte přímo u služby"
	lacks(t, h.page("adam", "/connections/mcp"), notice)
	h.exec(`INSERT INTO mcp_revocations(account_id,server_id,principal_id,server_name,url,kind,allow_private,sealed,failed)
		SELECT gen_random_uuid(),gen_random_uuid(),id,'Můj obchod','https://x.test','remote',false,'',true FROM principals WHERE name='eva'`)
	for _, c := range [][2]string{{"eva", "/connections/mcp"}, {"adam", "/connections/mcp"}, {"adam", "/settings/mcp"}} {
		has(t, h.page(c[0], c[1]), notice, "Můj obchod")
	}
}

// What the helper says about an app is shown whatever its state, and an app
// stopped for its disk space is not called a failed install.
func TestMCPAppMessagesAndDiskLimit(t *testing.T) {
	h := newMCPHub(t)
	to := h.to(h.sure("adam", "/settings/mcp/app", "name", "Poznámky", "slug", "notes", "kind", "npm",
		"reference", "notes@1.0.0", "memory", "256M", "cpus", "0.5", "understand", "1"))
	path, _, _ := strings.Cut(to, "?")
	req, err := h.dir.Request()
	if err != nil {
		t.Fatal(err)
	}
	report := func(state, reason, message string) string {
		t.Helper()
		if err := h.dir.SaveStatuses([]apps.Status{{ID: req.Apps[0].ID, Slug: "notes", Revision: 1, State: state,
			Reason: reason, Error: message}}); err != nil {
			t.Fatal(err)
		}
		return h.page("adam", path)
	}
	for _, state := range []string{apps.StateRunning, apps.StateStopped} {
		page := report(state, "", "Data této aplikace v poslední záloze CHYBÍ.")
		has(t, page, "Zpráva pomocníka", "v poslední záloze CHYBÍ")
		lacks(t, page, "Instalace se nepovedla", "Výpis z instalace")
	}
	for reason, want := range map[string][]string{
		apps.ReasonLimit:      {"zastavena: překročila limit místa", "HUB_APPS_DATA_LIMIT_MB", "i s daty"},
		apps.ReasonUnmeasured: {"zastavena: velikost dat nejde zjistit", "zkusí znovu"},
	} {
		page := report(apps.StateFailed, reason, "zpráva od pomocníka")
		has(t, page, append(want, "zpráva od pomocníka")...)
		lacks(t, page, "Instalace se nepovedla", "Výpis z instalace", "instalace se nepovedla")
		has(t, h.page("adam", "/settings/mcp"), want[0])
	}
	// A message about an earlier version of the app is not shown.
	if err := h.dir.SaveStatuses([]apps.Status{{ID: req.Apps[0].ID, Slug: "notes", Revision: 0, State: apps.StateFailed, Error: "stara chyba"}}); err != nil {
		t.Fatal(err)
	}
	lacks(t, h.page("adam", path), "stara chyba")
	// Without a reason it is what it was: a failed install.
	has(t, report(apps.StateFailed, "", "npm ERR"), "Instalace se nepovedla", "Výpis z instalace", "npm ERR")
}

// helper stands for a host helper that is running and has nothing left to do.
func (h *mcpHub) helper() {
	h.t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	raw := fmt.Sprintf(`{"helper_seen":%q,"installed":"1.1.0","state":"idle","last":{"action":"parts","result":"ok","at":%q}}`, now, now)
	file := filepath.Join(h.settings, settings.StatusFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(raw), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

// Switching the servers for AI off is never refused: without the helper the Hub
// stops using them at once and the helper stops the containers when it runs.
func TestMCPThePartOffNeedsNoHelper(t *testing.T) {
	for _, busy := range []bool{false, true} {
		h := newMCPHub(t)
		h.helper()
		h.on = false
		h.to(h.post("adam", "/settings/parts", "mcp", "1")) // its request waits
		h.on = true
		if busy { // alive, the request not carried out yet
			raw := fmt.Sprintf(`{"helper_seen":%q,"installed":"1.1.0","state":"idle"}`, time.Now().UTC().Format(time.RFC3339Nano))
			if err := os.WriteFile(filepath.Join(h.settings, settings.StatusFile), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		} else if err := os.RemoveAll(filepath.Join(h.settings, "host")); err != nil {
			t.Fatal(err)
		}
		before, _ := os.ReadFile(filepath.Join(h.settings, settings.RequestFile))
		path, hash := h.order()
		to := h.to(h.post("adam", "/settings/parts"))
		has(t, h.page("adam", to), "Servery pro AI jsou vypnuté", "./hub apps off", "pomocník")
		if parts, _, err := settings.Dir(h.settings).Parts(); err != nil || parts.MCP {
			t.Error(busy, "still on", parts, err)
		}
		h.status(h.post("adam", path+"/confirm", "hash", hash), http.StatusConflict)
		var state string
		if err := h.pool.QueryRow(context.Background(), `SELECT state FROM mcp_confirmations`).Scan(&state); err != nil || state != "canceled" {
			t.Error(busy, state, err)
		}
		// One record: nothing for the helper beside it that could disagree.
		if wish, _ := os.ReadFile(filepath.Join(h.settings, settings.HostPartsFile)); strings.Contains(string(wish), "mcp") {
			t.Error(busy, "a second record", string(wish))
		}
		if after, _ := os.ReadFile(filepath.Join(h.settings, settings.RequestFile)); string(after) != string(before) {
			t.Error(busy, "a waiting request was replaced")
		}
		// Switching on again needs the helper.
		if !busy {
			h.on = false // the api reads the saved choice
			h.status(h.post("adam", "/settings/parts", "mcp", "1"), http.StatusBadRequest)
		}
	}
}

// A change of the company part sent along does not keep the servers on.
func TestMCPThePartOffBesideTheCompanyPart(t *testing.T) {
	h := newMCPHub(t)
	h.helper()
	h.to(h.post("adam", "/settings/parts", "mcp", "1"))
	if err := os.RemoveAll(filepath.Join(h.settings, "host")); err != nil {
		t.Fatal(err)
	}
	to := h.to(h.post("adam", "/settings/parts", "company", "1"))
	has(t, h.page("adam", to), "Servery pro AI jsou vypnuté", "Firemní část zůstala beze změny")
	parts, _, err := settings.Dir(h.settings).Parts()
	if err != nil || parts.MCP || parts.Company {
		t.Error(parts, err)
	}
}

// What the helper is asked for does not repeat the choice of the part "mcp".
func TestMCPHostWishHasNoMCP(t *testing.T) {
	h := newMCPHub(t)
	h.helper()
	h.on = false
	h.to(h.post("adam", "/settings/parts", "mcp", "1"))
	wish, err := os.ReadFile(filepath.Join(h.settings, settings.HostPartsFile))
	if err != nil || strings.Contains(string(wish), "mcp") {
		t.Error(string(wish), err)
	}
}
