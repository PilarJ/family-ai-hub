package web

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

const inviteTTL = 48 * time.Hour

var profileLabels = map[domain.Profile]string{
	domain.ProfileAdult: i18n.T("dospělý"), domain.ProfileChild: i18n.T("dítě"),
	domain.ProfileVoice: i18n.T("hlasové zařízení"), domain.ProfileService: i18n.T("služba"),
	domain.ProfilePanel: i18n.T("nástěnný panel"),
}

var roleLabels = map[domain.Role]string{
	domain.RoleOwner: i18n.T("vlastník"), domain.RoleParent: i18n.T("rodič"), domain.RoleMember: i18n.T("člen (navrhuje)"),
	domain.RoleVoice: i18n.T("hlas (jen povolené)"), domain.RolePanel: i18n.T("panel (jen zveřejněné)"), domain.RoleHomeAdmin: i18n.T("správce domácnosti"),
	domain.RoleHomeReader: i18n.T("čtení domácnosti"), domain.RoleGuardian: i18n.T("opatrovník"),
	domain.RoleChildReader: i18n.T("dítě čte"), domain.RoleChildEditor: i18n.T("dítě čte i zapisuje"), domain.RoleWorkReader: i18n.T("čtení firmy"),
}

// Grantable roles, in the order offered. Private spaces are never granted.
var grantRoles = []domain.Role{
	domain.RoleParent, domain.RoleMember, domain.RoleVoice, domain.RolePanel, domain.RoleHomeAdmin, domain.RoleHomeReader,
	domain.RoleGuardian, domain.RoleChildReader, domain.RoleChildEditor,
}

var allTools = []string{
	domain.ToolWhoami, domain.ToolMemorySearch, domain.ToolMemorySave, domain.ToolMemoryUpdate, domain.ToolTaskCreate,
	domain.ToolTaskGet, domain.ToolTaskList, domain.ToolHomeRead, domain.ToolWorkInvoices,
}

type principalRow struct {
	domain.Principal
	Kind string
}

type spaceRow struct {
	Name, Members string
	Consent       bool
}

type adminView struct {
	People  []principalRow
	Adults  []option
	Spaces  []spaceRow
	Nodes   []domain.Node
	Events  []domain.AuditEvent
	Version string
}

func (u *UI) adminPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	ctx := r.Context()
	people, err := u.cfg.Accounts.ListPrincipals(ctx, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	list, err := u.cfg.Accounts.ListSpaces(ctx, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	nodes, err := u.cfg.Nodes.ListNodes(ctx)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	events, err := u.events(ctx, id, true)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := adminView{Nodes: nodes, Events: events, Version: u.cfg.Version}
	for _, p := range people {
		v.People = append(v.People, principalRow{p, label(profileLabels, p.Profile)})
		if p.Profile == domain.ProfileAdult && p.Status == "active" {
			v.Adults = append(v.Adults, option{p.Name, p.DisplayName})
		}
	}
	for _, s := range list {
		var members []string
		for _, m := range s.Members {
			members = append(members, m.Name+" ("+label(roleLabels, m.Role)+")")
		}
		v.Spaces = append(v.Spaces, spaceRow{s.Space.Slug, strings.Join(members, ", "), s.Space.CloudConsent})
	}
	u.render(w, r, id, http.StatusOK, "admin", i18n.T("Správa"), "admin", v)
}

func principalPath(name string) string { return "/admin/principals/" + url.PathEscape(name) }

func (u *UI) principalCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := domain.NewPrincipal{
		Name: strings.TrimSpace(r.PostFormValue("name")), DisplayName: strings.TrimSpace(r.PostFormValue("display_name")),
		Profile: domain.Profile(r.PostFormValue("profile")), HomeRole: domain.Role(r.PostFormValue("home_role")),
		Guardians: r.PostForm["guardian"], ChildCanWrite: r.PostFormValue("child_write") == "1",
	}
	// A new account comes with rights in the shared spaces.
	if !u.stepUp(w, r, id, "/admin") {
		return
	}
	p, err := u.cfg.Accounts.CreatePrincipal(r.Context(), id, in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, principalPath(p.Name)+"?msg=saved")
}

type toolRow struct {
	Name    string
	Allowed bool
}

type principalView struct {
	P             domain.Principal
	Kind, Path    string
	Person, Self  bool
	Tools         []toolRow
	Publish       []publishRow // of a shared device
	Grants        []struct{ Space, Role string }
	Spaces, Roles []option
	Connections   []connectionRow
}

func (u *UI) principal(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Principal, bool) {
	people, err := u.cfg.Accounts.ListPrincipals(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return domain.Principal{}, false
	}
	i := slices.IndexFunc(people, func(p domain.Principal) bool { return p.Name == r.PathValue("name") })
	if i < 0 {
		u.fail(w, r, id, domain.ErrNotFound)
		return domain.Principal{}, false
	}
	return people[i], true
}

// profileTools lists what the profile may use before any restriction.
func (u *UI) profileTools(p domain.Profile) []string {
	probe := domain.Identity{Principal: domain.Principal{Profile: p}}
	var out []string
	for _, t := range allTools {
		if probe.CanUseTool(t) {
			out = append(out, t)
		}
	}
	if u.cfg.Modules != nil {
		for _, o := range u.cfg.Modules.Catalog.All() {
			if slices.Contains(o.Profiles, p) {
				out = append(out, o.Name)
			}
		}
	}
	return out
}

func (u *UI) principalPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.principal(w, r, id)
	if !ok {
		return
	}
	list, err := u.cfg.Accounts.ListSpaces(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	connections, err := u.connectionRows(r.Context(), id, p.Name)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := principalView{P: p, Kind: label(profileLabels, p.Profile), Path: principalPath(p.Name),
		Person: isPerson(p), Self: p.ID == id.Principal.ID, Connections: connections}
	restricted := domain.Identity{Principal: p}
	for _, t := range u.profileTools(p.Profile) {
		v.Tools = append(v.Tools, toolRow{t, restricted.CanUseTool(t)})
	}
	if v.Publish, err = u.publishRows(r.Context(), id, p); err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, s := range list {
		if s.Space.Kind == domain.SpacePrivate {
			continue
		}
		v.Spaces = append(v.Spaces, option{s.Space.Slug, s.Space.Slug})
		for _, m := range s.Members {
			if m.Name == p.Name {
				v.Grants = append(v.Grants, struct{ Space, Role string }{s.Space.Slug, label(roleLabels, m.Role)})
			}
		}
	}
	for _, role := range grantRoles {
		v.Roles = append(v.Roles, option{string(role), roleLabels[role]})
	}
	u.render(w, r, id, http.StatusOK, "principal", p.DisplayName, "admin", v)
}

// done reports the result of an account change.
func (u *UI) done(w http.ResponseWriter, r *http.Request, id *domain.Identity, to string, err error) {
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, to+"?msg=changed")
}

func (u *UI) principalStatus(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	name, status := r.PathValue("name"), r.PostFormValue("status")
	if status != "active" && (status != "disabled" || r.PostFormValue("sure") != "1") {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Zablokování účtu potvrďte zaškrtnutím.")))
		return
	}
	if status == "disabled" && name == id.Principal.Name {
		u.fail(w, r, id, domain.ErrStateConflict.WithMessage(i18n.T("Vlastní účet zablokovat nelze.")))
		return
	}
	if !u.stepUp(w, r, id, principalPath(name)) {
		return
	}
	u.done(w, r, id, principalPath(name), u.cfg.Accounts.SetPrincipalStatus(r.Context(), id, name, status))
}

func (u *UI) principalTools(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.principal(w, r, id)
	if !ok || !u.stepUp(w, r, id, principalPath(p.Name)) {
		return
	}
	// nil means profile defaults; an empty non-nil list means no tool at all.
	chosen := []string{}
	for _, t := range u.profileTools(p.Profile) {
		if slices.Contains(r.PostForm["tool"], t) {
			chosen = append(chosen, t)
		}
	}
	if len(chosen) == len(u.profileTools(p.Profile)) {
		chosen = nil
	}
	u.done(w, r, id, principalPath(p.Name), u.cfg.Accounts.SetAllowedTools(r.Context(), id, p.Name, chosen))
}

type inviteLinkView struct {
	URL, Back string
	Expires   time.Time
}

func (u *UI) principalInvite(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.principal(w, r, id)
	if !ok || !u.need(w, r, id, isPerson(p)) {
		return
	}
	// The core refuses this as well: a stolen session must not replace the
	// login of its own account.
	if p.ID == id.Principal.ID {
		u.fail(w, r, id, domain.ErrForbidden.WithMessage(i18n.T("Odkaz na obnovu vlastního přihlášení z prohlížeče vytvořit nejde.")))
		return
	}
	// A prepared account may already hold rights; its first invitation is a
	// login like any other.
	if !u.stepUp(w, r, id, principalPath(p.Name)) {
		return
	}
	token, expires, err := u.cfg.Accounts.CreateInvite(r.Context(), id, p.Name, inviteTTL)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	scheme := "http://"
	if r.TLS != nil || u.cfg.SecureCookies {
		scheme = "https://"
	}
	u.render(w, r, id, http.StatusOK, "invite_link", i18n.T("Pozvánka pro ")+p.DisplayName, "admin",
		inviteLinkView{scheme + r.Host + "/invite/" + url.PathEscape(token), principalPath(p.Name), expires})
}

func (u *UI) principalGrant(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	name, space := r.PathValue("name"), r.PostFormValue("space")
	if !u.stepUp(w, r, id, principalPath(name)) {
		return
	}
	var err error
	if r.PostFormValue("revoke") == "1" {
		err = u.cfg.Accounts.RevokeGrant(r.Context(), id, name, space)
	} else {
		err = u.cfg.Accounts.Grant(r.Context(), id, name, space, domain.Role(r.PostFormValue("role")))
	}
	u.done(w, r, id, principalPath(name), err)
}

func (u *UI) principalRevoke(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	name := r.PathValue("name")
	rows, err := u.connectionRows(r.Context(), id, name)
	if err == nil {
		if !slices.ContainsFunc(rows, func(c connectionRow) bool { return c.ID == r.PathValue("id") }) {
			err = domain.ErrNotFound
		} else {
			err = u.cfg.Accounts.RevokeConnection(r.Context(), id, r.PathValue("id"))
		}
	}
	u.done(w, r, id, principalPath(name), err)
}
