package web

// Settings of the installation: Home Assistant, remote access and Claude Code.
// Only the owner gets here, on the private listener. The web writes the files
// of package settings and never touches Docker; the services follow the files.
// Tokens are write-only: no view carries one.

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
	"familyhub/internal/home"
	"familyhub/internal/i18n"
	"familyhub/internal/settings"
	"familyhub/internal/tunnel"
)

// HomeAdmin asks the adapter, which alone keeps the Home Assistant connection;
// *home.Service implements it.
type HomeAdmin interface {
	Connection(ctx context.Context) (home.Connection, error)
	Connect(ctx context.Context, haURL, token string) (home.SaveResult, error)
	Disconnect(ctx context.Context) (home.SaveResult, error)
	Test(ctx context.Context, haURL, token string) (string, error)
	Catalog(ctx context.Context) ([]home.CatalogEntry, error)
}

func (u *UI) settingsEnabled() bool { return u.cfg.Settings != "" }

func isOwner(id *domain.Identity) bool {
	return id.Principal.IsOwner && id.Principal.Profile == domain.ProfileAdult
}

func (u *UI) settingsRoutes(auth func(string, handler)) {
	if !u.settingsEnabled() {
		return
	}
	owner := func(pattern string, h handler) {
		auth(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if !u.need(w, r, id, isOwner(id)) {
				return
			}
			h(w, r, id)
		})
	}
	owner("GET /settings", u.settingsPage)
	// The pages of a part that is off lead to where it is switched on.
	house := func(pattern string, h handler) {
		owner(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if !u.parts(r.Context()).Home {
				redirect(w, r, "/settings/parts")
				return
			}
			h(w, r, id)
		})
	}
	house("GET /settings/home", u.haPage)
	house("POST /settings/home", u.haSave)
	house("POST /settings/home/disconnect", u.haDisconnect)
	house("GET /settings/home/entities", u.entitiesPage)
	house("POST /settings/home/entities", u.entitiesSave)
	owner("GET /settings/update", u.updatePage)
	owner("POST /settings/update/window", u.updateWindow)
	owner("POST /settings/update/check", u.updateCheck)
	owner("POST /settings/update/install", u.updateInstall)
	owner("GET /settings/parts", u.partsPage)
	owner("POST /settings/parts", u.partsSave)
	owner("GET /settings/remote", u.remotePage)
	owner("POST /settings/remote", u.remoteEnable)
	owner("POST /settings/remote/token", u.remoteToken)
	owner("POST /settings/remote/disable", u.remoteDisable)
}

// audited records a change; object names the setting, never its value.
func (u *UI) audited(r *http.Request, id *domain.Identity, op, object string) {
	if u.cfg.Pool == nil {
		return
	}
	if err := audit.Write(r.Context(), u.cfg.Pool, id, "settings."+op, "settings", object, "ok"); err != nil {
		slog.ErrorContext(r.Context(), "audit write failed", "operation", "settings."+op, "err", err)
	}
}

// formPage renders a settings page, with what went wrong with a submitted form.
func (u *UI) formPage(w http.ResponseWriter, r *http.Request, id *domain.Identity, page, title, problem string, v any) {
	u.renderProblem(w, r, id, pageStatus(problem), page, title, "settings", problem, v)
}

type settingsView struct {
	HA       haView
	Entities int
	Remote   remoteView
	Broken   []string
	Token    bool // may create a personal token
	Parts    domain.Parts
	OnlyHere bool // no other device reaches this address
	MCP      bool
}

// onlyThisComputer: the address given at the installation is a loopback one.
func onlyThisComputer(base string) bool { return connect.LocalOnly(base) }

func (u *UI) settingsPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := settingsView{HA: u.haState(r, id), Remote: u.remoteState(r, id), Token: canToken(id), Parts: u.parts(r.Context()),
		OnlyHere: onlyThisComputer(u.cfg.BaseURL), MCP: u.mcpOn(r.Context())}
	list, err := u.cfg.Settings.Entities()
	if err != nil {
		slog.ErrorContext(r.Context(), "settings", "err", err)
		v.Broken = append(v.Broken, i18n.T("seznam vybraných entit"))
	}
	v.Entities = len(list)
	if v.HA.Broken {
		v.Broken = append(v.Broken, i18n.T("připojení Home Assistantu"))
	}
	if v.Remote.Broken {
		v.Broken = append(v.Broken, i18n.T("vzdálený přístup"))
	}
	u.formPage(w, r, id, "settings", i18n.T("Nastavení"), "", v)
}

// ---- Home Assistant ----

type haView struct {
	URL, Input       string // stored address and what the form shows
	Connected        bool
	Broken           bool
	Down             bool // the adapter does not answer: nothing is known
	TestOK           bool
	Message, Problem string
	Diag             *haDiag // only when connected and nothing was submitted
	signIn
}

func (u *UI) haState(r *http.Request, id *domain.Identity) haView {
	c, err := u.cfg.HomeAdmin.Connection(r.Context())
	if err != nil {
		slog.WarnContext(r.Context(), "home adapter", "err", err)
	}
	return haView{URL: c.URL, Input: c.URL, Connected: c.Connected, Broken: c.Broken, Down: err != nil,
		signIn: u.signInState(r, id, "/settings/home", "")}
}

func (u *UI) haPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.haState(r, id)
	if v.Connected && !v.Down {
		v.Diag = u.haDiagnostics(r.Context())
	}
	u.formPage(w, r, id, "settings_home", "Home Assistant", "", v)
}

var adapterSilent = i18n.T("Služba, která čte domácnost, teď neodpovídá. ")

var testMessages = map[string]string{
	home.TestOK:            i18n.T("Spojení funguje."),
	home.TestInvalidURL:    i18n.T("Adresa musí začínat http:// nebo https://, například http://192.168.1.10:8123."),
	home.TestNotConfigured: i18n.T("Vyplňte adresu i token."),
	home.TestTokenNeeded:   i18n.T("Ke změněné adrese vložte token znovu. Uložený token posíláme jen na adresu, ke které byl uložen."),
	home.TestUnauthorized:  i18n.T("Home Assistant token odmítl. Vytvořte nový a vložte ho celý."),
	home.TestUnreachable:   i18n.T("Na této adrese nikdo neodpovídá. Zkontrolujte adresu a jestli Home Assistant běží."),
	home.TestNotHA:         i18n.T("Na této adrese neodpovídá Home Assistant. Zkontrolujte adresu i port (obvykle 8123)."),
	home.TestRedirect:      i18n.T("Adresa přesměrovává jinam. Zadejte přímo cílovou adresu (často https:// místo http://)."),
}

func (u *UI) haSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.haState(r, id)
	save := r.PostFormValue("action") != "test"
	rawURL := strings.TrimSpace(r.PostFormValue("url"))
	// Pasted tokens tend to carry line breaks.
	token := strings.Join(strings.Fields(r.PostFormValue("token")), "")
	v.Input = rawURL
	fail := func(problem string) {
		u.formPage(w, r, id, "settings_home", "Home Assistant", problem, v)
	}
	if v.Down {
		fail(adapterSilent + i18n.T("Nic se nezměnilo, zkuste to za chvíli."))
		return
	}
	if rawURL == "" {
		rawURL = v.URL // a broken state is replaced by the form
	}
	if rawURL == "" {
		fail(testMessages[home.TestNotConfigured])
		return
	}
	haURL, err := home.ParseHAURL(rawURL)
	if err != nil {
		fail(testMessages[home.TestInvalidURL])
		return
	}
	if token == "" {
		// Early words for the person; the adapter enforces the same itself.
		switch {
		case !v.Connected:
			fail(testMessages[home.TestNotConfigured])
			return
		case haURL != v.URL:
			fail(testMessages[home.TestTokenNeeded])
			return
		}
	}
	result, err := u.cfg.HomeAdmin.Test(r.Context(), haURL, token)
	if err != nil {
		slog.WarnContext(r.Context(), "home adapter test failed", "err", err)
		fail(adapterSilent + i18n.T("Nic se nezměnilo, zkuste to za chvíli."))
		return
	}
	message := testMessages[result]
	if message == "" {
		message = i18n.T("Spojení se nepodařilo ověřit.")
	}
	switch {
	case result != home.TestOK && save:
		fail(message + i18n.T(" Nic se neuložilo."))
	case !save:
		v.TestOK, v.Message = result == home.TestOK, message
		u.formPage(w, r, id, "settings_home", "Home Assistant", "", v)
	default:
		// Where the Hub connects and as whom is as sensitive as a password.
		// A changed address comes with a token, so a given token covers both.
		if token != "" && !u.confirmed(w, r, id, v.signIn, fail) {
			return
		}
		saved, err := u.cfg.HomeAdmin.Connect(r.Context(), haURL, token)
		if err != nil {
			slog.ErrorContext(r.Context(), "home adapter save failed", "err", err)
			// The request may have reached it: nothing is claimed either way.
			fail(i18n.T("Službě, která čte domácnost, se změnu nepodařilo předat nebo potvrdit. Obnovte stránku a zkontrolujte, co platí."))
			return
		}
		if saved.Result != home.TestOK {
			fail(testMessages[saved.Result] + i18n.T(" Nic se neuložilo."))
			return
		}
		u.audited(r, id, "ha.save", "home-assistant")
		if saved.Unsynced {
			redirect(w, r, "/settings/home?msg=ha_saved_unsynced")
			return
		}
		redirect(w, r, "/settings/home?msg=ha_saved")
	}
}

func (u *UI) haDisconnect(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.formPage(w, r, id, "settings_home", "Home Assistant", i18n.T("Odpojení potvrďte zaškrtnutím."), u.haState(r, id))
		return
	}
	v := u.haState(r, id)
	if v.Down {
		u.formPage(w, r, id, "settings_home", "Home Assistant", adapterSilent+i18n.T("Nic se nezměnilo, zkuste to za chvíli."), v)
		return
	}
	removed, err := u.cfg.HomeAdmin.Disconnect(r.Context())
	if err != nil {
		slog.ErrorContext(r.Context(), "home adapter disconnect failed", "err", err)
		u.formPage(w, r, id, "settings_home", "Home Assistant",
			i18n.T("Odpojení se nepodařilo provést nebo potvrdit. Obnovte stránku a zkontrolujte, co platí."), v)
		return
	}
	u.audited(r, id, "ha.disconnect", "home-assistant")
	if removed.Unsynced {
		redirect(w, r, "/settings/home?msg=ha_removed_unsynced")
		return
	}
	redirect(w, r, "/settings/home?msg=ha_removed")
}

// ---- remote access ----

var tunnelStates = map[string]struct{ Label, Tone string }{
	tunnel.Off:        {i18n.T("vypnuto"), ""},
	tunnel.Connecting: {i18n.T("připojuje se"), "warn"},
	tunnel.Connected:  {i18n.T("připojeno"), "good"},
	tunnel.Failed:     {i18n.T("nepodařilo se připojit"), "bad"},
}

type remoteView struct {
	Demo, Enabled, Broken bool
	URL, Input, MCP       string
	HasToken              bool
	State, Tone           string
	signIn
}

func (u *UI) remoteState(r *http.Request, id *domain.Identity) remoteView {
	t, err := u.cfg.Settings.Tunnel()
	if err != nil {
		slog.ErrorContext(r.Context(), "settings", "err", err)
	}
	token, _ := u.cfg.Settings.TunnelToken()
	v := remoteView{Demo: u.cfg.Demo, Enabled: t.Enabled && !u.cfg.Demo, Broken: err != nil,
		URL: t.PublicURL, Input: t.PublicURL, HasToken: token != "", State: i18n.T("zatím neznámý"), Tone: "warn"}
	if v.Enabled {
		v.MCP = t.PublicURL + "/mcp"
	}
	v.signIn = u.signInState(r, id, "/settings/remote", "./hub tunnel enable")
	if st, ok := tunnel.ReadStatus(u.cfg.TunnelStatusFile); ok {
		if s, known := tunnelStates[st.State]; known {
			v.State, v.Tone = s.Label, s.Tone
		}
		// The supervisor has not noticed the new setting yet.
		if st.State == tunnel.Off && v.Enabled {
			v.State, v.Tone = i18n.T("spouští se"), "warn"
		}
	}
	return v
}

func (u *UI) remotePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.formPage(w, r, id, "settings_remote", i18n.T("Vzdálený přístup"), "", u.remoteState(r, id))
}

func (u *UI) remoteProblem(w http.ResponseWriter, r *http.Request, id *domain.Identity, v remoteView, problem string) {
	u.formPage(w, r, id, "settings_remote", i18n.T("Vzdálený přístup"), problem, v)
}

// reauthorized confirms a change of the internet exposure.
func (u *UI) reauthorized(w http.ResponseWriter, r *http.Request, id *domain.Identity, v remoteView) bool {
	if u.cfg.Demo {
		u.fail(w, r, id, domain.ErrForbidden.WithMessage(i18n.T("Demo se do internetu nevystavuje. Vzdálený přístup má jen ostrá instalace.")))
		return false
	}
	return u.confirmed(w, r, id, v.signIn, func(problem string) { u.remoteProblem(w, r, id, v, problem) })
}

func (u *UI) remoteEnable(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.remoteState(r, id)
	v.Input = strings.TrimSpace(r.PostFormValue("public_url"))
	if !u.reauthorized(w, r, id, v) {
		return
	}
	publicURL, err := settings.ParsePublicURL(v.Input)
	if err != nil {
		u.remoteProblem(w, r, id, v, err.Error())
		return
	}
	var token string
	if raw := strings.TrimSpace(r.PostFormValue("token")); raw != "" {
		if token, err = settings.ParseTunnelToken(raw); err != nil {
			u.remoteProblem(w, r, id, v, err.Error())
			return
		}
	} else if !v.HasToken {
		u.remoteProblem(w, r, id, v, i18n.T("Vložte token tunelu z Cloudflare (krok 2 v návodu)."))
		return
	}
	if r.PostFormValue("sure") != "1" {
		u.remoteProblem(w, r, id, v, i18n.T("Zapnutí potvrďte zaškrtnutím."))
		return
	}
	if err := u.cfg.CheckPublic(r.Context(), publicURL); err != nil {
		slog.ErrorContext(r.Context(), "public listener check failed", "err", err)
		u.remoteProblem(w, r, id, v, i18n.T("Kontrola před zapnutím neprošla: ")+err.Error()+i18n.T(". Nic se nezapnulo."))
		return
	}
	if token != "" {
		if err := u.cfg.Settings.SaveTunnelToken(token); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	if err := u.cfg.Settings.SaveTunnel(settings.Tunnel{PublicURL: publicURL, Enabled: true}); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "tunnel.enable", "tunnel")
	redirect(w, r, "/settings/remote?msg=tunnel_on")
}

func (u *UI) remoteToken(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.remoteState(r, id)
	if !u.reauthorized(w, r, id, v) {
		return
	}
	if !v.Enabled {
		u.remoteProblem(w, r, id, v, i18n.T("Vzdálený přístup není zapnutý."))
		return
	}
	token, err := settings.ParseTunnelToken(r.PostFormValue("token"))
	if err != nil {
		u.remoteProblem(w, r, id, v, err.Error())
		return
	}
	if err := u.cfg.Settings.SaveTunnelToken(token); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "tunnel.token", "tunnel")
	redirect(w, r, "/settings/remote?msg=tunnel_token")
}

// remoteDisable needs no password: closing is always the safe direction.
func (u *UI) remoteDisable(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	t, _ := u.cfg.Settings.Tunnel() // a broken file is replaced
	if err := u.cfg.Settings.SaveTunnel(settings.Tunnel{PublicURL: t.PublicURL}); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if err := u.cfg.Settings.RemoveTunnelToken(); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "tunnel.disable", "tunnel")
	redirect(w, r, "/settings/remote?msg=tunnel_off")
}

// staleChoices offers how old a value may get before it is marked stale.
var staleChoices = []option{{"", i18n.T("nehlídat")}, {"10m", i18n.T("10 minut")}, {"30m", i18n.T("30 minut")}, {"1h", i18n.T("1 hodina")}, {"24h", i18n.T("1 den")}}

func staleValue(d home.Duration) string {
	if d == 0 {
		return ""
	}
	s := time.Duration(d).String()
	// "15m0s" reads as "15m".
	if t, ok := strings.CutSuffix(s, "m0s"); ok {
		s = t + "m"
	}
	if t, ok := strings.CutSuffix(s, "h0m"); ok {
		s = t + "h"
	}
	return s
}

func staleOptions(current string) []option {
	if slices.ContainsFunc(staleChoices, func(o option) bool { return o.Value == current }) {
		return staleChoices
	}
	return append(slices.Clone(staleChoices), option{current, current})
}
