package web

import (
	"net/http"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/apps"
	"familyhub/internal/connect"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// ---- an own address ----

type mcpAddView struct {
	signIn
	In     connect.ServerInput
	Rohlik bool
}

// The only template: its address and terms were read on 29. 12. 2026.
var rohlik = connect.ServerInput{Slug: "rohlik", Name: i18n.T("Rohlík"), URL: "https://mcp.rohlik.cz/mcp",
	Auth: "oauth", AccountMode: "member"}

func (u *UI) showAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string, v mcpAddView) {
	v.signIn = u.signInState(r, id, "/settings/mcp/add", "")
	u.renderProblem(w, r, id, status, "mcp_add", i18n.T("Přidat server"), "settings", problem, v)
}

func (u *UI) mcpAddPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v := mcpAddView{In: connect.ServerInput{Auth: "none", AccountMode: "household"}}
	if r.URL.Query().Get("template") == "rohlik" {
		v = mcpAddView{In: rohlik, Rohlik: true}
	}
	u.showAdd(w, r, id, http.StatusOK, "", v)
}

func (u *UI) mcpAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := connect.ServerInput{Kind: "remote",
		Slug: formText(r, "slug"), Name: formText(r, "name"), URL: formText(r, "url"),
		AllowPrivate: r.PostFormValue("allow_private") == "1", AllowWiderResource: r.PostFormValue("wider") == "1",
		Auth: r.PostFormValue("auth"), Header: formText(r, "header"), AccountMode: r.PostFormValue("account_mode"),
		ClientID: formText(r, "client_id"), ClientSecret: formText(r, "client_secret")}
	v := mcpAddView{In: in, Rohlik: in.URL == rohlik.URL}
	v.In.ClientSecret = "" // never sent back
	show := func(status int, problem string) { u.showAdd(w, r, id, status, problem, v) }
	if t := formText(r, "timeout"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil {
			show(http.StatusBadRequest, i18n.T("Časový limit zadejte číslem v sekundách."))
			return
		}
		in.TimeoutSeconds, v.In.TimeoutSeconds = n, n
	}
	if !u.confirmed(w, r, id, u.signInState(r, id, "/settings/mcp/add", ""), func(p string) { show(http.StatusBadRequest, p) }) {
		return
	}
	serverID, err := u.cfg.MCP.AddServer(r.Context(), id, in)
	if err != nil {
		u.refused(w, r, id, err, show)
		return
	}
	// A shared key can be given at once; own accounts each member links himself.
	if secret := formText(r, "secret"); secret != "" && (in.Auth == "bearer" || in.Auth == "header") && in.AccountMode == "household" {
		if err := u.cfg.MCP.SetSecret(r.Context(), id, serverID, secret); err != nil {
			u.fail(w, r, id, err)
			return
		}
	}
	redirect(w, r, "/settings/mcp/"+serverID+"?msg=mcp_added")
}

// ---- a local app ----

const maxAppSecrets = 20

type secretRow struct {
	Name   string
	Stored bool // a value is kept unless a new one is typed
}

type mcpAppView struct {
	signIn
	Action              string
	D                   apps.Definition
	Command, Args, LAN  string // one entry per line
	Port                string
	Secrets             []secretRow
	Edit, SecretsLost   bool
	Memories, CPUChoice []string
}

func (u *UI) showApp(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string, v mcpAppView) {
	v.signIn = u.signInState(r, id, v.Action, "")
	v.Command, v.Args, v.LAN = strings.Join(v.D.Command, "\n"), strings.Join(v.D.Args, "\n"), strings.Join(v.D.LAN, "\n")
	if v.D.Port != 0 {
		v.Port = strconv.Itoa(v.D.Port)
	}
	for range 3 {
		if len(v.Secrets) < maxAppSecrets {
			v.Secrets = append(v.Secrets, secretRow{})
		}
	}
	v.Memories, v.CPUChoice = apps.Memories, apps.CPUs
	title := i18n.T("Přidat místní aplikaci")
	if v.Edit {
		title = i18n.T("Změnit aplikaci")
	}
	u.renderProblem(w, r, id, status, "mcp_app", title, "settings", problem, v)
}

func (u *UI) mcpAppNew(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showApp(w, r, id, http.StatusOK, "", mcpAppView{Action: "/settings/mcp/app",
		D: apps.Definition{Kind: apps.KindImage, Memory: apps.Memories[0], CPUs: apps.CPUs[0]}})
}

func (u *UI) storedApp(w http.ResponseWriter, r *http.Request, id *domain.Identity) (mcpAppView, bool) {
	list, _, err := u.apps(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return mcpAppView{}, false
	}
	i := slices.IndexFunc(list, func(a connect.App) bool { return a.ServerID == r.PathValue("id") })
	if i < 0 {
		u.fail(w, r, id, domain.ErrNotFound)
		return mcpAppView{}, false
	}
	v := mcpAppView{Action: serverPath(r) + "/app", D: list[i].Definition, Edit: true}
	v.SecretsLost = list[i].SecretsLost
	for _, name := range v.D.Secrets {
		v.Secrets = append(v.Secrets, secretRow{name, !v.SecretsLost})
	}
	return v, true
}

func (u *UI) mcpAppEdit(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if v, ok := u.storedApp(w, r, id); ok {
		u.showApp(w, r, id, http.StatusOK, "", v)
	}
}

// lines are the non-empty lines of a text area.
func lines(r *http.Request, name string) []string {
	var out []string
	for _, l := range strings.Split(formText(r, name), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// appForm reads the form; problem is "" when it can go on.
func appForm(r *http.Request) (in connect.AppInput, problem string) {
	d := apps.Definition{Slug: formText(r, "slug"), Name: formText(r, "name"), Kind: r.PostFormValue("kind"),
		Reference: formText(r, "reference"), Command: lines(r, "command"), Args: lines(r, "args"), Path: formText(r, "path"),
		Internet: r.PostFormValue("internet") == "1", LAN: lines(r, "lan"), Memory: r.PostFormValue("memory"),
		CPUs: r.PostFormValue("cpus"), ImageUser: r.PostFormValue("image_user") == "1"}
	if p := formText(r, "port"); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil {
			problem = i18n.T("Port zadejte číslem.")
		}
		d.Port = n
	}
	in.Secrets = map[string]string{}
	names, values := r.PostForm["secret_name"], r.PostForm["secret_value"]
	for i, name := range names {
		name, value := strings.TrimSpace(name), ""
		if i < len(values) {
			value = strings.TrimSpace(values[i])
		}
		switch {
		case name != "":
			d.Secrets = append(d.Secrets, name)
			if value != "" {
				in.Secrets[name] = value
			}
		case value != "":
			problem = i18n.T("U tajné hodnoty chybí název proměnné.")
		}
	}
	in.Definition = d
	if problem == "" && r.PostFormValue("understand") != "1" {
		problem = i18n.T("Potvrďte zaškrtnutím, že víte, že jde o cizí program.")
	}
	return in, problem
}

// submitApp checks the form and the password, then lets save store the app.
func (u *UI) submitApp(w http.ResponseWriter, r *http.Request, id *domain.Identity, v mcpAppView, save func(connect.AppInput) (string, error), msg string) {
	in, problem := appForm(r)
	v.D = in.Definition
	// Values typed now are not sent back; what is stored stays marked.
	stored := v.Secrets
	v.Secrets = nil
	for _, name := range in.Definition.Secrets {
		v.Secrets = append(v.Secrets, secretRow{name, slices.Contains(stored, secretRow{name, true})})
	}
	show := func(status int, problem string) { u.showApp(w, r, id, status, problem, v) }
	bad := func(p string) { show(http.StatusBadRequest, p) }
	if problem != "" {
		bad(problem)
		return
	}
	if !u.confirmed(w, r, id, u.signInState(r, id, v.Action, ""), bad) {
		return
	}
	serverID, err := save(in)
	if err != nil {
		u.refused(w, r, id, err, show)
		return
	}
	redirect(w, r, "/settings/mcp/"+serverID+"?msg="+msg)
}

func (u *UI) mcpAppAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.submitApp(w, r, id, mcpAppView{Action: "/settings/mcp/app"}, func(in connect.AppInput) (string, error) {
		return u.cfg.MCP.AddApp(r.Context(), id, in)
	}, "mcp_app_added")
}

func (u *UI) mcpAppUpdate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	v, ok := u.storedApp(w, r, id)
	if !ok {
		return
	}
	u.submitApp(w, r, id, v, func(in connect.AppInput) (string, error) {
		return r.PathValue("id"), u.cfg.MCP.UpdateApp(r.Context(), id, r.PathValue("id"), in)
	}, "mcp_app_added")
}
