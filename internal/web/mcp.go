package web

// The owner's pages of other MCP servers: the list, one server with its tools
// and permissions, and adding either kind. Credentials are typed next to the
// password; every other widening of access goes through stepUp. Taking access
// away never asks.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
	"familyhub/internal/ui"
)

// MCP is the service of other MCP servers; *connect.Service implements it.
type MCP interface {
	Servers(context.Context, *domain.Identity) ([]connect.Server, error)
	AddServer(context.Context, *domain.Identity, connect.ServerInput) (string, error)
	SetServerEnabled(ctx context.Context, actor *domain.Identity, serverID string, enabled bool) error
	RemoveServer(ctx context.Context, actor *domain.Identity, serverID string) error
	TestServer(ctx context.Context, actor *domain.Identity, serverID string) (*connect.SyncResult, error)
	Tools(ctx context.Context, actor *domain.Identity, serverID string) ([]connect.Tool, error)
	Approve(ctx context.Context, actor *domain.Identity, toolID, class, fingerprint string) error
	Block(ctx context.Context, actor *domain.Identity, toolID string) error
	SetGrant(ctx context.Context, actor *domain.Identity, toolID, member string, granted bool) error

	SetClient(ctx context.Context, actor *domain.Identity, serverID, clientID, clientSecret string) error
	CancelWaiting(context.Context, *domain.Identity) error
	Unrevoked(context.Context, *domain.Identity) ([]connect.Unrevoked, error)

	Apps(context.Context, *domain.Identity) ([]connect.App, error)
	AddApp(context.Context, *domain.Identity, connect.AppInput) (string, error)
	UpdateApp(ctx context.Context, actor *domain.Identity, serverID string, in connect.AppInput) error
	SetAppRunning(ctx context.Context, actor *domain.Identity, serverID string, running bool) error
	RemoveApp(ctx context.Context, actor *domain.Identity, serverID string, removeData bool) error

	MyAccounts(context.Context, *domain.Identity) ([]connect.Account, error)
	SetSecret(ctx context.Context, actor *domain.Identity, serverID, value string) error
	Disconnect(ctx context.Context, actor *domain.Identity, serverID string) error
	StartLink(ctx context.Context, actor *domain.Identity, serverID string) (string, error)
	FinishLink(context.Context, *domain.Identity, connect.Callback) (string, error)
	ConnectionServers(ctx context.Context, actor *domain.Identity, connectionID string) ([]connect.ConnectionServer, error)
	SetOffered(ctx context.Context, actor *domain.Identity, connectionID, serverID string, offered bool) error

	Fresh(context.Context, *domain.Identity) error
	Confirmations(context.Context, *domain.Identity) ([]connect.Confirmation, error)
	Confirmation(ctx context.Context, actor *domain.Identity, id string) (*connect.Confirmation, error)
	Confirm(ctx context.Context, actor *domain.Identity, id, hash string, again bool) (*connect.Confirmation, error)
	Undecided(context.Context, *domain.Identity) (int, error)
	Reject(ctx context.Context, actor *domain.Identity, id string) error
}

// appRefresh is how often a page of an app being started or stopped reloads.
const appRefresh = 5

var mcpOff = i18n.T("Servery pro AI jsou vypnuté. Vlastník je zapne v Nastavení, Části Hubu.")

func (u *UI) mcpOn(ctx context.Context) bool { return u.cfg.MCP != nil && u.parts(ctx).MCP }

func (u *UI) mcpRoutes(auth func(string, handler)) {
	if u.cfg.MCP == nil {
		return
	}
	member := func(pattern string, h handler) {
		auth(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if !u.mcpOn(r.Context()) {
				u.fail(w, r, id, domain.ErrNotFound.WithMessage(mcpOff))
				return
			}
			h(w, r, id)
		})
	}
	owner := func(pattern string, h handler) {
		member(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if u.need(w, r, id, isOwner(id)) {
				h(w, r, id)
			}
		})
	}
	owner("GET /settings/mcp", u.mcpList)
	owner("GET /settings/mcp/add", u.mcpAddPage)
	owner("POST /settings/mcp/add", u.mcpAdd)
	owner("GET /settings/mcp/app", u.mcpAppNew)
	owner("POST /settings/mcp/app", u.mcpAppAdd)
	owner("GET /settings/mcp/{id}", u.mcpServer)
	owner("GET /settings/mcp/{id}/app", u.mcpAppEdit)
	owner("POST /settings/mcp/{id}/app", u.mcpAppUpdate)
	owner("POST /settings/mcp/{id}/test", u.mcpTest)
	owner("POST /settings/mcp/{id}/client", u.mcpClient)
	owner("POST /settings/mcp/{id}/enabled", u.mcpEnabled)
	owner("POST /settings/mcp/{id}/remove", u.mcpRemove)
	owner("POST /settings/mcp/{id}/grants", u.mcpGrants)
	owner("POST /settings/mcp/{id}/decide", u.mcpDecide)
	owner("POST /settings/mcp/{id}/tools/{tool}/approve", u.mcpApprove)
	owner("POST /settings/mcp/{id}/tools/{tool}/block", u.mcpBlock)

	member("GET /connections/mcp", u.mcpAccounts)
	member("POST /connections/mcp/accounts/{id}/secret", u.mcpSecret)
	member("POST /connections/mcp/accounts/{id}/link", u.mcpLink)
	member("POST /connections/mcp/accounts/{id}/disconnect", u.mcpDisconnect)
	member("POST /connections/mcp/offered/{id}", u.mcpOffered)
	member("GET "+connect.CallbackPath, u.mcpCallback)
	member("GET "+connect.ConfirmationPath+"{$}", u.mcpConfirmationsSlash)
	member("GET /connections/mcp/confirmations", u.mcpConfirmations)
	member("GET /connections/mcp/confirmations/{id}", u.mcpConfirmation)
	member("POST /connections/mcp/confirmations/{id}/confirm", u.mcpConfirm)
	member("POST /connections/mcp/confirmations/{id}/reject", u.mcpReject)
}

// refused shows an expected failure where it happened; the rest is an error page.
func (u *UI) refused(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error, show func(status int, message string)) {
	e := domain.AsError(err)
	if e.Code == domain.ErrInternal.Code {
		u.fail(w, r, id, err)
		return
	}
	show(e.Status, e.Message)
}

// shown spells out the invisible and direction-changing characters of a text
// that somebody else wrote.
func shown(s string) string {
	return invisible.Show(strings.ReplaceAll(s, "\r\n", "\n"))
}

// indented lays JSON out for reading; only white space is added. spell is
// shown, or invisible.Show where every character counts.
func indented(raw []byte, spell func(string) string) string {
	var b bytes.Buffer
	if json.Indent(&b, raw, "", "  ") != nil {
		return spell(string(raw))
	}
	return spell(b.String())
}

// ---- the list ----

type mcpRow struct {
	connect.Server
	State, Tone string // of a local app
}

type mcpListView struct {
	Servers []mcpRow
	Apps    bool // local apps can run here
	Waiting bool // some app is on its way somewhere
	Lost    []lostApp

	Unrevoked []connect.Unrevoked
}

// lostApp is an app whose stored secrets cannot be read.
type lostApp struct{ ID, Name string }

func lostApps(list []connect.App) (out []lostApp) {
	for _, a := range list {
		if a.SecretsLost {
			out = append(out, lostApp{a.ServerID, a.Definition.Name})
		}
	}
	return out
}

// appState words what the helper reported.
func appState(a connect.App) (text, tone string) {
	st := a.Status
	switch {
	case a.Wanted == "removed":
		return i18n.T("odstraňuje se"), "warn"
	case st.State == "" || st.Revision != a.Revision:
		return i18n.T("instaluje se"), "warn"
	case st.State == "failed" && st.Reason == apps.ReasonLimit:
		return i18n.T("zastavena: překročila limit místa"), "bad"
	case st.State == "failed" && st.Reason == apps.ReasonUnmeasured:
		return i18n.T("zastavena: velikost dat nejde zjistit"), "bad"
	case st.State == "failed":
		return i18n.T("instalace se nepovedla"), "bad"
	case st.State != a.Wanted && a.Wanted == "stopped":
		return i18n.T("zastavuje se"), "warn"
	case st.State != a.Wanted:
		return i18n.T("spouští se"), "warn"
	case st.State == "running":
		return i18n.T("běží"), "good"
	}
	return i18n.T("zastaveno"), ""
}

// apps reads the local apps; ok is false where they cannot run.
func (u *UI) apps(ctx context.Context, id *domain.Identity) (list []connect.App, ok bool, err error) {
	list, err = u.cfg.MCP.Apps(ctx, id)
	if err != nil && domain.AsError(err).Code == domain.ErrUnavailable.Code {
		return nil, false, nil
	}
	return list, err == nil, err
}

func (u *UI) mcpList(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	servers, err := u.cfg.MCP.Servers(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	apps, can, err := u.apps(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := mcpListView{Apps: can, Lost: lostApps(apps)}
	if v.Unrevoked, err = u.cfg.MCP.Unrevoked(r.Context(), id); err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, s := range servers {
		row := mcpRow{Server: s}
		if i := slices.IndexFunc(apps, func(a connect.App) bool { return a.ServerID == s.ID }); i >= 0 {
			row.State, row.Tone = appState(apps[i])
			v.Waiting = v.Waiting || row.Tone == "warn"
		}
		v.Servers = append(v.Servers, row)
	}
	p := u.page(r, id, i18n.T("Servery pro AI"), "settings", "", v)
	if v.Waiting {
		p.Refresh = appRefresh
	}
	ui.Render(w, u.pages["mcp"], http.StatusOK, p)
}

// ---- one server ----

type grantBox struct {
	Value, Label string
	Checked      bool
}

type toolView struct {
	connect.Tool
	Seen, Schema, OldSeen, OldSchema string
	Grantable                        []grantBox
	Ack                              string // the class that waits for "I know"
	Choice                           string // in the form that decides about many tools
}

// Undecided tells whether the tool is new. One that changed since its approval
// is not: that needs a comparison, one by one.
func (t toolView) Undecided() bool { return t.Present && t.State == "pending" && !t.Changed }

type mcpServerView struct {
	signIn
	Lost              []lostApp
	S                 connect.Server
	App               *connect.App
	AppState, AppTone string
	Tools             []toolView
	Allowed           bool // some tool can be granted
	Undecided         int  // new tools, decided about in one form
	People            []grantBox
}

func (u *UI) serverData(r *http.Request, id *domain.Identity) (mcpServerView, error) {
	var v mcpServerView
	ctx, serverID := r.Context(), r.PathValue("id")
	servers, err := u.cfg.MCP.Servers(ctx, id)
	if err != nil {
		return v, err
	}
	i := slices.IndexFunc(servers, func(s connect.Server) bool { return s.ID == serverID })
	if i < 0 {
		return v, domain.ErrNotFound
	}
	v.S = servers[i]
	v.signIn = u.signInState(r, id, serverPath(r), "")
	apps, _, err := u.apps(ctx, id)
	if err != nil {
		return v, err
	}
	v.Lost = lostApps(apps)
	if i := slices.IndexFunc(apps, func(a connect.App) bool { return a.ServerID == serverID }); i >= 0 {
		v.App = &apps[i]
		v.AppState, v.AppTone = appState(apps[i])
	}
	tools, err := u.cfg.MCP.Tools(ctx, id, serverID)
	if err != nil {
		return v, err
	}
	people, err := u.cfg.Accounts.ListPrincipals(ctx, id)
	if err != nil {
		return v, err
	}
	for _, p := range people {
		if p.Status == "active" && p.Profile != domain.ProfileService {
			v.People = append(v.People, grantBox{p.Name, p.DisplayName, slices.Contains(r.PostForm["p"], p.Name)})
		}
	}
	for _, t := range tools {
		x := toolView{Tool: t, Seen: shown(connect.DescriptionForAI(v.S.Name, t.Class, t.Description)),
			Schema: indented(t.InputSchema, shown)}
		if x.Undecided() {
			v.Undecided++
			x.Choice = r.PostFormValue("c-" + t.ID)
		}
		if t.Changed {
			x.OldSeen = shown(connect.DescriptionForAI(v.S.Name, t.Class, t.ApprovedDescription))
			x.OldSchema = indented(t.ApprovedSchema, shown)
		}
		if t.Present && t.State == "allowed" {
			v.Allowed = true
			for _, p := range people {
				if p.Status != "active" || p.Profile == domain.ProfileService ||
					p.Profile == domain.ProfileVoice && t.Class != connect.ClassRead {
					continue
				}
				x.Grantable = append(x.Grantable, grantBox{t.ID + "/" + p.Name, p.DisplayName, slices.Contains(t.Grants, p.Name)})
			}
		}
		v.Tools = append(v.Tools, x)
	}
	return v, nil
}

// showServer renders the page of a server, with what went wrong with a form.
func (u *UI) showServer(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem, ackTool, ackClass string) {
	v, err := u.serverData(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for i := range v.Tools {
		if v.Tools[i].ID == ackTool {
			v.Tools[i].Ack = ackClass
		}
	}
	p := u.page(r, id, shown(v.S.Name), "settings", problem, v)
	// Only a page asked for by its address can be loaded again.
	if v.AppTone == "warn" && r.Method == http.MethodGet {
		p.Refresh = appRefresh
	}
	ui.Render(w, u.pages["mcp_server"], status, p)
}

func (u *UI) mcpServer(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showServer(w, r, id, http.StatusOK, "", "", "")
}

func serverPath(r *http.Request) string { return "/settings/mcp/" + r.PathValue("id") }

// serverDone finishes a change of a server: back to its page, or the reason on it.
func (u *UI) serverDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error, msg string) {
	if err != nil {
		u.refused(w, r, id, err, func(status int, message string) { u.showServer(w, r, id, status, message, "", "") })
		return
	}
	redirect(w, r, serverPath(r)+"?msg="+msg)
}

func (u *UI) mcpTest(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_, err := u.cfg.MCP.TestServer(r.Context(), id, r.PathValue("id"))
	u.serverDone(w, r, id, err, "mcp_tested")
}

// mcpClient stores a client registered by hand; neither value is sent back.
func (u *UI) mcpClient(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	bad := func(p string) { u.showServer(w, r, id, http.StatusBadRequest, p, "", "") }
	if !u.confirmed(w, r, id, u.signInState(r, id, serverPath(r), ""), bad) {
		return
	}
	u.serverDone(w, r, id, u.cfg.MCP.SetClient(r.Context(), id, r.PathValue("id"),
		formText(r, "client_id"), formText(r, "client_secret")), "saved")
}

func (u *UI) mcpEnabled(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	on := r.PostFormValue("enabled") == "1"
	if on && !u.stepUp(w, r, id, serverPath(r)) {
		return
	}
	// An app is stopped and started, so that what it should be says so too.
	apps, _, err := u.apps(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	set := u.cfg.MCP.SetServerEnabled
	if slices.ContainsFunc(apps, func(a connect.App) bool { return a.ServerID == r.PathValue("id") }) {
		set = u.cfg.MCP.SetAppRunning
	}
	u.serverDone(w, r, id, set(r.Context(), id, r.PathValue("id"), on), "changed")
}

func (u *UI) mcpRemove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.showServer(w, r, id, http.StatusBadRequest, i18n.T("Potvrďte zaškrtnutím, že chcete server odstranit."), "", "")
		return
	}
	if !u.stepUp(w, r, id, serverPath(r)) {
		return
	}
	v, err := u.serverData(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if v.App != nil {
		err = u.cfg.MCP.RemoveApp(r.Context(), id, v.S.ID, r.PostFormValue("data") == "1")
	} else {
		err = u.cfg.MCP.RemoveServer(r.Context(), id, v.S.ID)
	}
	if err != nil {
		u.serverDone(w, r, id, err, "")
		return
	}
	redirect(w, r, "/settings/mcp?msg=mcp_removed")
}

func (u *UI) mcpApprove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	toolID, class := r.PathValue("tool"), r.PostFormValue("class")
	tools, err := u.cfg.MCP.Tools(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	i := slices.IndexFunc(tools, func(t connect.Tool) bool { return t.ID == toolID })
	switch {
	case i < 0:
		u.fail(w, r, id, domain.ErrNotFound)
		return
	case class == "":
		u.showServer(w, r, id, http.StatusBadRequest, i18n.T("Vyberte, co nástroj dělá."), "", "")
		return
	}
	if warning := connect.Warning(class, tools[i].ReadOnlyHint, tools[i].DestructiveHint); warning != "" && r.PostFormValue("ack") != "1" {
		u.showServer(w, r, id, http.StatusBadRequest, shown(tools[i].Name)+": "+warning, toolID, class)
		return
	}
	if !u.stepUp(w, r, id, serverPath(r)) {
		return
	}
	u.serverDone(w, r, id, u.cfg.MCP.Approve(r.Context(), id, toolID, class, r.PostFormValue("fingerprint")), "saved")
}

// mcpDecide decides about many new tools at once, with one password. A tool
// without a choice stays as it is. The people ticked get every tool allowed
// here; a voice device only those that read.
func (u *UI) mcpDecide(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_ = r.ParseForm()
	v, err := u.serverData(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	bad := func(p string) { u.showServer(w, r, id, http.StatusBadRequest, p, "", "") }
	var chosen []toolView
	var disputed []string
	for _, t := range v.Tools {
		if t.Choice == "" {
			continue
		}
		chosen = append(chosen, t)
		if t.Choice != "block" && connect.Warning(t.Choice, t.ReadOnlyHint, t.DestructiveHint) != "" {
			disputed = append(disputed, shown(t.Name))
		}
	}
	switch {
	case len(chosen) == 0:
		bad(i18n.T("U žádného nástroje jste nevybrali, co dělá."))
		return
	case len(disputed) > 0 && r.PostFormValue("ack") != "1":
		bad(i18n.T("Server o těchto nástrojích tvrdí něco jiného, než jste vybrali: ") + strings.Join(disputed, ", ") +
			i18n.T(". Zkontrolujte je, případně rozpor potvrďte zaškrtnutím. Nic se neuložilo."))
		return
	}
	if !u.stepUp(w, r, id, serverPath(r)) {
		return
	}
	people, err := u.cfg.Accounts.ListPrincipals(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, t := range chosen {
		if t.Choice == "block" {
			err = u.cfg.MCP.Block(r.Context(), id, t.ID)
		} else {
			// The definition on the page, not the one of this moment.
			err = u.cfg.MCP.Approve(r.Context(), id, t.ID, t.Choice, r.PostFormValue("f-"+t.ID))
		}
		if err != nil {
			u.serverDone(w, r, id, err, "")
			return
		}
		if t.Choice == "block" {
			continue
		}
		for _, p := range people {
			if !slices.Contains(r.PostForm["p"], p.Name) || p.Status != "active" || p.Profile == domain.ProfileService ||
				p.Profile == domain.ProfileVoice && t.Choice != connect.ClassRead {
				continue
			}
			if err := u.cfg.MCP.SetGrant(r.Context(), id, t.ID, p.Name, true); err != nil {
				u.serverDone(w, r, id, err, "")
				return
			}
		}
	}
	redirect(w, r, serverPath(r)+"?msg=saved")
}

func (u *UI) mcpBlock(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.serverDone(w, r, id, u.cfg.MCP.Block(r.Context(), id, r.PathValue("tool")), "changed")
}

// mcpGrants makes the ticked boxes the permissions of the tools that were on
// the page; tools that were not stay as they are.
func (u *UI) mcpGrants(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.stepUp(w, r, id, serverPath(r)) {
		return
	}
	v, err := u.serverData(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, t := range v.Tools {
		if !slices.Contains(r.PostForm["tool"], t.ID) {
			continue
		}
		for _, box := range t.Grantable {
			want := slices.Contains(r.PostForm["g"], box.Value)
			if want == box.Checked {
				continue
			}
			_, member, _ := strings.Cut(box.Value, "/")
			if err := u.cfg.MCP.SetGrant(r.Context(), id, t.ID, member, want); err != nil {
				u.serverDone(w, r, id, err, "")
				return
			}
		}
	}
	redirect(w, r, serverPath(r)+"?msg=saved")
}
