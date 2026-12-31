package web

// Updates of the installation and its optional parts. The web only writes what
// the owner wishes into package settings; the helper on the host
// (./hub update-agent) does the work and reports back in status.json.

import (
	"context"
	"html/template"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/release"
	"familyhub/internal/settings"
	"familyhub/internal/ui"
)

const (
	helperSilent  = 10 * time.Minute // the helper reports every two minutes
	longOperation = time.Hour        // it may be silent while it installs
	requestValid  = 10 * time.Minute
)

// parts tells which optional parts are on.
func (u *UI) parts(ctx context.Context) domain.Parts {
	if u.cfg.Parts == nil {
		return domain.AllParts
	}
	return u.cfg.Parts(ctx)
}

// signIn is how the person confirms a sensitive change: by their password, or,
// without one, by having just signed in at the external provider.
type signIn struct {
	External, Recent bool
	TriedAgain       bool   // came back from "sign in again"
	Back, Command    string // where to return, and the way in a terminal
}

// Reauth is the way to sign in again and come back. Back is one of our own
// paths, without a query.
func (v signIn) Reauth() template.URL {
	return template.URL("/oauth/oidc/start?reauth=1&return_to=" + v.Back + "%3Freauth%3D1")
}

func (u *UI) signInState(r *http.Request, id *domain.Identity, back, command string) signIn {
	v := signIn{Back: back, Command: command, TriedAgain: r.URL.Query().Get("reauth") != ""}
	var err error
	if v.External, v.Recent, err = u.cfg.ExternalSignIn(r.Context(), id); err != nil {
		slog.ErrorContext(r.Context(), "sign-in check failed", "err", err)
		v.External, v.Recent = false, false // the password is asked for
	}
	return v
}

// confirmed lets a sensitive change through; a forgotten open browser must not
// be enough. problem renders the page again.
func (u *UI) confirmed(w http.ResponseWriter, r *http.Request, id *domain.Identity, v signIn, problem func(string)) bool {
	if v.External {
		if !v.Recent {
			problem(i18n.T("Od přihlášení uběhla delší doba. Přihlaste se znovu a změnu odešlete ještě jednou."))
		}
		return v.Recent
	}
	if err := u.cfg.VerifyPassword(r.Context(), id, r.PostFormValue("password")); err != nil {
		if domain.AsError(err).Code == domain.ErrUnauthorized.Code {
			problem(i18n.T("Heslo nesouhlasí. Zadejte heslo, kterým se přihlašujete do Hubu."))
		} else {
			u.fail(w, r, id, err)
		}
		return false
	}
	return true
}

// hostState is what the files say about the helper right now.
type hostState struct {
	Status           settings.HostStatus
	Request          settings.Request
	Running, Broken  bool
	Busy             bool // a request waits or an operation runs
	Waiting, Expired bool // the request: not picked up yet, or never
	Checking         bool // busy only with looking for a new version
}

func (u *UI) hostState(ctx context.Context) hostState {
	var h hostState
	status, found, err := u.cfg.Settings.HostStatus()
	if err != nil {
		slog.ErrorContext(ctx, "settings", "err", err)
		h.Broken = true
	}
	now := time.Now()
	age := now.Sub(status.HelperSeen)
	working := found && status.State != settings.StateIdle
	h.Status = status
	h.Running = found && (age < helperSilent || working && age < longOperation)

	req, err := u.cfg.Settings.Request()
	if err != nil {
		slog.WarnContext(ctx, "settings", "err", err) // the next request replaces it
	}
	h.Request = req
	if req.ID != "" {
		handled := found && status.State == settings.StateIdle && (status.RequestID == req.ID ||
			status.Last != nil && status.Last.Action == req.Action && status.Last.At.After(req.At) ||
			req.Action == settings.ActionCheck && status.LastCheck.After(req.At))
		old := now.Sub(req.At)
		h.Waiting = !handled && old > -time.Minute && old < requestValid
		h.Expired = !handled && !h.Waiting && old >= requestValid && old < 24*time.Hour
	}
	h.Busy = h.Waiting || h.Running && working
	// Only another wish must not be replaced by an installation; a check may be.
	h.Checking = h.Running && h.Busy && (!h.Waiting || req.Action == settings.ActionCheck) &&
		(!working || status.State == settings.StateChecking)
	return h
}

// installed is the version that runs; the helper knows it best.
func (u *UI) installed(s settings.HostStatus) string {
	if s.Installed != "" {
		return s.Installed
	}
	return u.cfg.Version
}

// newer returns the available release if it is newer than the installed one.
func (u *UI) newer(s settings.HostStatus) *settings.Available {
	if s.Available == nil {
		return nil
	}
	if c, err := release.CompareVersions(s.Available.Version, u.installed(s)); err != nil || c <= 0 {
		return nil
	}
	return s.Available
}

// banner tells the owner on the first page that something waits for them.
func (u *UI) banner(ctx context.Context) string {
	status, _, err := u.cfg.Settings.HostStatus()
	if err != nil {
		return ""
	}
	if status.Cleanup {
		return i18n.T("Po poslední operaci zbývá úklid a připomínky zatím nemusí chodit. Na počítači s Hubem spusťte ./hub start.")
	}
	if l := status.Last; l != nil && l.Action == settings.ActionUpdate && (l.Result == settings.ResultFailed || l.Result == settings.ResultRolledBack) {
		return i18n.T("Poslední aktualizace se nepovedla.")
	}
	if a := u.newer(status); a != nil {
		return i18n.T("Je k dispozici nová verze ") + a.Version + "."
	}
	return ""
}

// ---- updates ----

var busyTexts = map[string]string{
	settings.StateChecking:    i18n.T("Hledá se nová verze."),
	settings.StateDownloading: i18n.T("Stahuje se nová verze."),
	settings.StateUpdating:    i18n.T("Instaluje se nová verze. Hub na chvíli přestane odpovídat."),
	settings.StateParts:       i18n.T("Mění se části Hubu."),
	settings.StateUnknown:     i18n.T("Pomocník dělá něco, čemu tato verze nerozumí."),
}

var resultTexts = map[string]struct{ Text, Tone string }{
	settings.ResultOK:         {i18n.T("povedlo se"), "good"},
	settings.ResultFailed:     {i18n.T("nepovedlo se"), "bad"},
	settings.ResultRolledBack: {i18n.T("nepovedlo se, Hub jsme vrátili na předchozí verzi"), "bad"},
	settings.ResultRefused:    {i18n.T("odmítnuto"), "warn"},
}

var actionTexts = map[string]string{
	settings.ActionCheck: i18n.T("Hledání nové verze"), settings.ActionUpdate: i18n.T("Aktualizace"), settings.ActionParts: i18n.T("Změna částí Hubu"),
	settings.ActionPanel: i18n.T("Změna brány panelu"),
}

type updateView struct {
	hostState
	signIn
	Installed, BusyText string
	Available           *settings.Available
	FailedBefore        bool
	CanInstall          bool // a mere check does not stand in the way
	UpToDate            bool
	ActionText          string
	ResultText, Tone    string
	Choice              settings.Update
	BrokenChoice        bool
}

func (u *UI) updateState(r *http.Request, id *domain.Identity) updateView {
	v := updateView{hostState: u.hostState(r.Context()), signIn: u.signInState(r, id, "/settings/update", i18n.T("./hub update VERZE"))}
	s := v.Status
	v.Installed, v.Available = u.installed(s), u.newer(s)
	v.UpToDate = v.Available == nil && s.CheckError == "" && !s.LastCheck.IsZero()
	v.CanInstall = v.Available != nil && v.Running && (!v.Busy || v.Checking)
	if v.Available != nil {
		v.FailedBefore = slices.Contains(s.FailedVersions, v.Available.Version)
	}
	if v.Busy {
		v.BusyText = busyTexts[s.State]
		if v.BusyText == "" {
			v.BusyText = i18n.T("Čeká se, až si požadavek převezme pomocník (do dvou minut).")
		}
	}
	if l := s.Last; l != nil {
		v.ActionText, v.ResultText, v.Tone = actionTexts[l.Action], resultTexts[l.Result].Text, resultTexts[l.Result].Tone
		if s.Cleanup && l.Result == settings.ResultOK {
			v.ResultText, v.Tone = i18n.T("čeká na úklid"), "warn"
		}
	}
	var err error
	if v.Choice, err = u.cfg.Settings.Update(); err != nil {
		slog.ErrorContext(r.Context(), "settings", "err", err)
		v.BrokenChoice = true
	}
	return v
}

// refreshSeconds is how often a page follows a running operation.
const refreshSeconds = 10

func (u *UI) showUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity, v updateView, problem string) {
	p := u.page(r, id, i18n.T("Aktualizace"), "settings", problem, v)
	if v.Busy {
		p.Refresh = refreshSeconds
	}
	ui.Render(w, u.pages["settings_update"], pageStatus(problem), p)
}

func (u *UI) updatePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showUpdate(w, r, id, u.updateState(r, id), "")
}

func (u *UI) updateWindow(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	choice := settings.Update{Mode: r.PostFormValue("mode"), WindowStart: r.PostFormValue("window_start"), WindowEnd: r.PostFormValue("window_end")}
	if err := choice.Check(); err != nil {
		u.showUpdate(w, r, id, u.updateState(r, id), err.Error())
		return
	}
	// Turning automatic updates on installs versions without anyone present, so
	// it is confirmed like an installation.
	// A broken stored choice means manual.
	current, err := u.cfg.Settings.Update()
	if choice.Mode == "auto" && (err != nil || current.Mode != "auto") {
		state := u.updateState(r, id)
		if !u.confirmed(w, r, id, state.signIn, func(problem string) { u.showUpdate(w, r, id, state, problem) }) {
			return
		}
	}
	if err := u.cfg.Settings.SaveUpdate(choice); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.audited(r, id, "update.mode", choice.Mode)
	redirect(w, r, "/settings/update?msg=saved")
}

const ()

var noHelper = i18n.T("Pomocník pro aktualizace neběží. Zapněte ho na počítači s Hubem příkazem ./hub update-agent enable a zkuste to znovu.")

var alreadyBusy = i18n.T("Jedna operace už čeká nebo běží. Počkejte, až skončí.")

// ask writes a request for the helper.
func (u *UI) ask(w http.ResponseWriter, r *http.Request, id *domain.Identity, action, version string) bool {
	if _, err := u.cfg.Settings.SaveRequest(action, version, time.Now()); err != nil {
		u.fail(w, r, id, err)
		return false
	}
	object := action
	if version != "" {
		object = version
	}
	u.audited(r, id, "update."+action, object)
	return true
}

func (u *UI) updateCheck(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.updateState(r, id)
	switch {
	case !v.Running:
		u.showUpdate(w, r, id, v, noHelper)
	case v.Busy:
		u.showUpdate(w, r, id, v, alreadyBusy)
	case u.ask(w, r, id, settings.ActionCheck, ""):
		redirect(w, r, "/settings/update")
	}
}

func (u *UI) updateInstall(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.updateState(r, id)
	problem := func(text string) { u.showUpdate(w, r, id, v, text) }
	version := r.PostFormValue("version")
	switch {
	case !v.Running:
		problem(noHelper)
	case v.Busy && !v.Checking:
		problem(alreadyBusy)
	case v.Available == nil || version != v.Available.Version:
		problem(i18n.T("Nabídka verzí se mezitím změnila. Zkontrolujte ji a odešlete znovu."))
	case u.confirmed(w, r, id, v.signIn, problem) && u.ask(w, r, id, settings.ActionUpdate, version):
		redirect(w, r, "/settings/update")
	}
}

// ---- optional parts ----

type partsView struct {
	hostState
	Parts  domain.Parts
	Remote remoteView
}

func (u *UI) partsState(r *http.Request, id *domain.Identity) partsView {
	v := partsView{hostState: u.hostState(r.Context()), Parts: u.parts(r.Context()), Remote: u.remoteState(r, id)}
	// The host may have switched the company part without the web.
	if on, known, err := u.cfg.Settings.Company(time.Now()); err != nil {
		slog.ErrorContext(r.Context(), "settings", "err", err)
	} else if known {
		v.Parts.Company = on
	}
	return v
}

func (u *UI) showParts(w http.ResponseWriter, r *http.Request, id *domain.Identity, v partsView, problem string) {
	p := u.page(r, id, i18n.T("Části Hubu"), "settings", problem, v)
	if v.Busy {
		p.Refresh = refreshSeconds
	}
	ui.Render(w, u.pages["settings_parts"], pageStatus(problem), p)
}

func (u *UI) partsPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showParts(w, r, id, u.partsState(r, id), "")
}

func (u *UI) partsSave(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := u.partsState(r, id)
	on := func(name string) bool { return r.PostFormValue(name) == "1" }
	next := domain.Parts{Home: on("home"), Studio: on("studio"), Company: on("company"), MCP: on("mcp")}
	// A file nobody can read leaves the state unknown: cancel, and repair it.
	before, _, unread := u.cfg.Settings.Parts()
	if unread != nil {
		slog.ErrorContext(r.Context(), "settings", "err", unread)
	}
	// The company part and the gateway run in containers of their own: only the
	// helper can start and stop them, so it is asked only for a change. The
	// servers for AI can be switched off without it all the same: the Hub stops
	// using them at once and the helper follows when it runs.
	off := !next.MCP && (v.Parts.MCP || unread != nil)
	company := next.Company != v.Parts.Company
	away := !v.Running || v.Busy
	if away && (company || next.MCP && !v.Parts.MCP) {
		if !off {
			why := noHelper
			if v.Running {
				why = alreadyBusy
			}
			u.showParts(w, r, id, v, why+i18n.T(" Nic se neuložilo."))
			return
		}
		next.Company = v.Parts.Company
	}
	containers := next.Company != v.Parts.Company || next.MCP != v.Parts.MCP
	// Orders waiting for a person end when the servers for AI are switched off,
	// and none comes back when they are switched on.
	cancel := func() error {
		if u.cfg.MCP == nil {
			return nil
		}
		return u.cfg.MCP.CancelWaiting(r.Context(), id)
	}
	if unread != nil || next.MCP && !before.MCP {
		if err := cancel(); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	if err := u.cfg.Settings.SaveParts(next); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if !next.MCP {
		if err := cancel(); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	u.audited(r, id, "parts.save", "parts")
	if away && off {
		// The record saved above is all: the helper takes the containers down
		// when it runs.
		msg := "mcp_off"
		if company {
			msg = "mcp_off_company"
		}
		redirect(w, r, "/settings/parts?msg="+msg)
		return
	}
	if containers {
		if err := u.cfg.Settings.SaveHostCompany(next.Company); err != nil {
			u.fail(w, r, id, err)
			return
		}
		if !u.ask(w, r, id, settings.ActionParts, "") {
			return
		}
	}
	redirect(w, r, "/settings/parts?msg=saved")
}
