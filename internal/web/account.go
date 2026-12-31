package web

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

type homeView struct{ States []domain.HomeState }

func (u *UI) homePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, id.CanUseTool(domain.ToolHomeRead)) {
		return
	}
	if !u.parts(r.Context()).Home {
		u.fail(w, r, id, domain.ErrNotFound.WithMessage(i18n.T("Domácnost je v tomto Hubu vypnutá.")))
		return
	}
	aliases, err := u.cfg.Home.Aliases(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	var v homeView
	for _, a := range aliases {
		s, err := u.cfg.Home.Read(r.Context(), id, a.Alias)
		if err != nil {
			s = domain.HomeState{Alias: a.Alias, Label: a.Label} // shown as unavailable
		}
		v.States = append(v.States, s)
	}
	u.render(w, r, id, http.StatusOK, "home", i18n.T("Domácnost"), "home", v)
}

type check struct {
	Name, Capability, Mode, Version, Status, Note string
	At                                            time.Time
}

type connector struct {
	Client, Cost string
	key          string // matches the client column of connector_checks
	Checks       []check
}

// catalogue summarises the documentation of the clients (2026-12-28). Nothing in it
// counts as tested; only rows of connector_checks do.
var catalogue = []connector{
	{Client: "Claude Code", key: "claude code", Cost: i18n.T("Tarif potřebný pro samotné MCP neověřeno. Připojuje se osobním tokenem v domácí síti.")},
	{Client: i18n.T("Claude (web a iPhone)"), key: "claude", Cost: i18n.T("Vlastní konektor lze podle dokumentace přidat i na bezplatném tarifu (jeden). Přidání přímo v telefonu je v beta provozu.")},
	{Client: "Dot (OpenAI)", key: "dot", Cost: i18n.T("Dostupnost podle tarifu se zavádí postupně. Použití vlastního MCP serveru neověřeno.")},
	{Client: "ChatGPT", key: "chatgpt", Cost: i18n.T("Zdroje si protiřečí v tom, které tarify a zda i iPhone umí vlastní MCP server. Neověřeno.")},
	{Client: "Grok", key: "grok", Cost: i18n.T("Vlastní konektor dokumentace uvádí pro web. Potřebný tarif, iPhone a hlas neověřeno.")},
	{Client: "Home Assistant Assist", key: "assist", Cost: i18n.T("Náklady závisí na zvoleném konverzačním agentovi. Neověřeno.")},
}

var checkStatus = map[string]string{
	"verified": i18n.T("ověřeno"), "failed": i18n.T("selhalo"), "simulated": i18n.T("simulováno"),
	"unsupported": i18n.T("nepodporováno"), "not_run": i18n.T("neprovedeno"),
}

// The capabilities the live guide (scripts/live.sh) records. A worker takes a
// task over, submits a proposal and its result is checked; it is not an MCP
// client. An unknown name is shown as it was recorded.
var checkCapability = map[string]string{
	"memory_search": i18n.T("čtení paměti"), "memory_save": i18n.T("zápis do paměti"),
	"task_create": i18n.T("založení úkolu"), "task_get": i18n.T("dohledání úkolu"), "device_revoke": i18n.T("odvolání zařízení"),
	"task_claim": i18n.T("převzetí úkolu"), "propose": i18n.T("odevzdání návrhu"), "result_check": i18n.T("ověření výsledku"),
}

// connectorTable adds the latest recorded check of every capability. A step
// skipped later does not hide an earlier result.
func (u *UI) connectorTable(ctx context.Context) ([]connector, error) {
	out := slices.Clone(catalogue)
	if u.cfg.Pool == nil {
		return out, nil
	}
	rows, err := u.cfg.Pool.Query(ctx, `SELECT DISTINCT ON (client, mode, capability)
		client, capability, mode, client_version, status, note, checked_at
		FROM connector_checks ORDER BY client, mode, capability, status = 'not_run', checked_at DESC`)
	if err != nil {
		return nil, err
	}
	var client string
	var c check
	_, err = pgx.ForEachRow(rows, []any{&client, &c.Capability, &c.Mode, &c.Version, &c.Status, &c.Note, &c.At}, func() error {
		c.Name = client
		c.Status = label(checkStatus, c.Status)
		c.Capability = label(checkCapability, c.Capability)
		// The live guide records names like "claude-code-ha".
		name := strings.ReplaceAll(strings.ToLower(client), "-", " ")
		i := slices.IndexFunc(out, func(k connector) bool { return k.key != "" && strings.Contains(name, k.key) })
		if i < 0 {
			i = slices.IndexFunc(out, func(k connector) bool { return k.Client == client })
		}
		if i < 0 {
			i, out = len(out), append(out, connector{Client: client, Cost: i18n.T("Neověřeno.")})
		}
		out[i].Checks = append(out[i].Checks, c)
		return nil
	})
	return out, err
}

type connectionRow struct {
	domain.Connection
	Label   string
	Current bool
}

var kindLabels = map[domain.ConnectionKind]string{
	domain.ConnOAuth: i18n.T("aplikace"), domain.ConnPAT: i18n.T("osobní token"), domain.ConnSession: i18n.T("přihlášení v prohlížeči"),
}

var audienceLabels = map[domain.Audience]string{
	domain.AudiencePrivate: i18n.T("domácí síť"), domain.AudiencePublic: i18n.T("z internetu"),
}

func (u *UI) connectionRows(ctx context.Context, id *domain.Identity, principal string) ([]connectionRow, error) {
	all, err := u.cfg.Accounts.ListConnections(ctx, id, principal)
	if err != nil {
		return nil, err
	}
	var out []connectionRow
	for _, c := range all {
		if c.RevokedAt == nil {
			label := label(kindLabels, c.Kind) + " · " + audienceLabels[c.Audience]
			out = append(out, connectionRow{c, label, c.ID == id.ConnectionID})
		}
	}
	return out, nil
}

type connectionsView struct {
	Connections []connectionRow
	Catalogue   []connector
	CanToken    bool
	HasPassword bool
	MCP         bool // other MCP servers are on
}

// Personal tokens are for developer tools of adults.
func canToken(id *domain.Identity) bool { return id.Principal.Profile == domain.ProfileAdult }

func (u *UI) connections(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	rows, err := u.connectionRows(r.Context(), id, id.Principal.Name)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	table, err := u.connectorTable(r.Context())
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "connections", i18n.T("Připojení"), "connections", connectionsView{rows, table, canToken(id), !u.signInState(r, id, "/connections", "").External, u.mcpOn(r.Context())})
}

func (u *UI) ownConnection(w http.ResponseWriter, r *http.Request, id *domain.Identity) (connectionRow, bool) {
	rows, err := u.connectionRows(r.Context(), id, id.Principal.Name)
	if err != nil {
		u.fail(w, r, id, err)
		return connectionRow{}, false
	}
	i := slices.IndexFunc(rows, func(c connectionRow) bool { return c.ID == r.PathValue("id") })
	if i < 0 {
		u.fail(w, r, id, domain.ErrNotFound)
		return connectionRow{}, false
	}
	return rows[i], true
}

func (u *UI) revokePage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	c, ok := u.ownConnection(w, r, id)
	if !ok {
		return
	}
	u.render(w, r, id, http.StatusOK, "confirm", i18n.T("Odvolat připojení?"), "connections", confirmView{
		Action: "/connections/" + c.ID + "/revoke", Back: "/connections", Text: c.ClientName, Button: i18n.T("Odvolat"),
		Note: i18n.T("Aplikace ztratí přístup okamžitě. Ostatní připojení zůstanou."),
	})
}

func (u *UI) revoke(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	c, ok := u.ownConnection(w, r, id)
	if !ok {
		return
	}
	if err := u.cfg.Accounts.RevokeConnection(r.Context(), id, c.ID); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if c.Current {
		u.cfg.ClearSession(w, u.cfg.SecureCookies)
		redirect(w, r, "/oauth/login?return_to=%2F")
		return
	}
	redirect(w, r, "/connections?msg=revoked")
}

type tokenView struct{ Token, Name, Base string }

func (u *UI) createToken(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.need(w, r, id, canToken(id)) {
		return
	}
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len([]rune(name)) > 60 {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Pojmenujte token (nejvýš 60 znaků).")))
		return
	}
	if !u.stepUp(w, r, id, "/connections") {
		return
	}
	token, c, err := u.cfg.Accounts.CreatePAT(r.Context(), id, id.Principal.Name, name)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "token", i18n.T("Nový osobní token"), "connections", tokenView{token, c.ClientName, u.cfg.BaseURL})
}

// mayDecide mirrors who owns the cloud consent of a space.
func mayDecide(a domain.Access) bool {
	switch a.Space.Kind {
	case domain.SpacePrivate:
		return a.Role == domain.RoleOwner
	case domain.SpaceParents, domain.SpaceFamily:
		return a.Role == domain.RoleParent
	case domain.SpaceChild:
		return a.Role == domain.RoleGuardian
	case domain.SpaceHome:
		return a.Role == domain.RoleHomeAdmin
	}
	return false
}

type consentRow struct {
	Slug, Name string
	Consent    bool
}

type privacyView struct{ Spaces []consentRow }

func (u *UI) privacy(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	var v privacyView
	if id.Principal.Profile == domain.ProfileAdult {
		for _, a := range id.Access {
			if mayDecide(a) {
				v.Spaces = append(v.Spaces, consentRow{a.Space.Slug, spaceLabel(a), a.Space.CloudConsent})
			}
		}
	}
	u.render(w, r, id, http.StatusOK, "privacy", i18n.T("Soukromí"), "privacy", v)
}

func (u *UI) consent(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	access, err := id.ResolveSpace(r.PostFormValue("space"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if !u.need(w, r, id, id.Principal.Profile == domain.ProfileAdult && mayDecide(access)) {
		return
	}
	if err := u.cfg.Accounts.SetCloudConsent(r.Context(), id, access.Space.Slug, r.PostFormValue("consent") == "1"); err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/privacy?msg=changed")
}

type auditView struct{ Events []domain.AuditEvent }

const auditLimit = 100

func (u *UI) events(ctx context.Context, id *domain.Identity, all bool) ([]domain.AuditEvent, error) {
	if u.cfg.Pool == nil {
		return nil, nil
	}
	if u.cfg.Modules == nil { // the company realm has none
		return audit.List(ctx, u.cfg.Pool, id, id.CanUseTool, all, auditLimit)
	}
	var out []domain.AuditEvent
	err := u.cfg.Modules.Reading(ctx, id, func(c *ops.Call) (err error) {
		out, err = audit.List(ctx, c.Tx, c.ID, func(tool string) bool { return c.May(ctx, tool) }, all, auditLimit)
		return err
	})
	return out, err
}

func (u *UI) auditOwn(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	events, err := u.events(r.Context(), id, false)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "audit", i18n.T("Moje aktivita"), "privacy", auditView{events})
}
