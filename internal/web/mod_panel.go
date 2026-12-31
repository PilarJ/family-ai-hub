package web

// The wall panel in Home Assistant: its account, what it may show, its token
// and how to pair. All of it is the owner's.

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/panel"
	"familyhub/internal/tlsgen"
	"familyhub/internal/ui"
)

const panelPath = "/settings/panel"

func (u *UI) panelRoutes(owner func(string, handler)) {
	owner("GET /settings/panel", u.panelPage)
	owner("POST /settings/panel/accounts", u.panelCreate)
	owner("POST /settings/panel/gate", u.panelGate)
	owner("POST /settings/panel/{name}/publish", u.panelPublish)
	owner("POST /settings/panel/{name}/token", u.panelToken)
	owner("POST /settings/panel/{name}/connections/{id}/revoke", u.panelRevoke)
}

type panelChoice struct {
	Value, Label string
	On           bool
}

type panelAccount struct {
	P           domain.Principal
	Path        string
	Modules     []panelChoice
	Records     []panelChoice // single lists and calendars
	Connections []connectionRow
}

type panelView struct {
	Accounts    []panelAccount
	Address     string
	Fingerprint string // of the certificate of this listener; empty without TLS
	Plain       bool   // the address is not HTTPS
	Token       string // shown once, right after it was made
	Account     string // whose token
	Gate        gateView
}

func (u *UI) panelView(r *http.Request, id *domain.Identity) (panelView, error) {
	ctx := r.Context()
	v := panelView{Address: u.cfg.BaseURL}
	if v.Address == "" {
		v.Address = "http://" + r.Host
		if r.TLS != nil {
			v.Address = "https://" + r.Host
		}
	}
	v.Plain = !strings.HasPrefix(v.Address, "https://")
	if u.cfg.CertFile != "" {
		fp, err := tlsgen.Fingerprint(u.cfg.CertFile)
		if err != nil {
			slog.WarnContext(ctx, "certificate fingerprint", "err", err)
		}
		v.Fingerprint = fp
	}
	v.Gate = u.gateState(ctx)
	// With the gate on, it is what Home Assistant is paired with.
	if v.Gate.On {
		v.Address, v.Fingerprint, v.Plain = v.Gate.Address, v.Gate.Fingerprint, false
	}
	people, err := u.cfg.Accounts.ListPrincipals(ctx, id)
	if err != nil {
		return v, err
	}
	for _, p := range people {
		if p.Profile != domain.ProfilePanel || p.Status != "active" {
			continue
		}
		a := panelAccount{P: p, Path: panelPath + "/" + p.Name}
		if a.Connections, err = u.connectionRows(ctx, id, p.Name); err != nil {
			return v, err
		}
		if err := u.cfg.Modules.Within(ctx, id, "record_find", "", ops.Read, func(c *ops.Call) error {
			return u.panelChoices(ctx, c, &a)
		}); err != nil {
			return v, err
		}
		v.Accounts = append(v.Accounts, a)
	}
	return v, nil
}

func (u *UI) panelChoices(ctx context.Context, c *ops.Call, a *panelAccount) error {
	published, err := panel.Published(ctx, c, a.P.ID)
	if err != nil {
		return err
	}
	on := u.cfg.Modules.ModulesOn(ctx)
	for _, m := range domain.Modules {
		if !u.cfg.Modules.Catalog.Shows(m.Key, domain.ProfilePanel) {
			continue
		}
		label := m.Name
		if !on[m.Key] {
			label += i18n.T(" (modul je vypnutý)")
		}
		a.Modules = append(a.Modules, panelChoice{m.Key, label, published[m.Key][""]})
	}
	records, err := panel.Containers(ctx, c)
	if err != nil {
		return err
	}
	for _, x := range records {
		kind := i18n.T("seznam ")
		if x.Kind == "calendar" {
			kind = i18n.T("kalendář ")
		}
		label := kind + x.Title
		if !on[x.Module] {
			label += i18n.T(" (modul je vypnutý)")
		}
		a.Records = append(a.Records, panelChoice{x.Module + ":" + x.ID, label, published[x.Module][x.ID]})
	}
	return nil
}

func (u *UI) panelShow(w http.ResponseWriter, r *http.Request, id *domain.Identity, token, account string) {
	v, err := u.panelView(r, id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v.Token, v.Account = token, account
	p := u.page(r, id, i18n.T("Nástěnka v Home Assistantu"), "settings", "", v)
	if v.Gate.Busy {
		p.Refresh = refreshSeconds
	}
	ui.Render(w, u.pages["panel_settings"], http.StatusOK, p)
}

func (u *UI) panelPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.panelShow(w, r, id, "", "")
}

func (u *UI) panelCreate(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := domain.NewPrincipal{Name: strings.TrimSpace(r.PostFormValue("name")),
		DisplayName: strings.TrimSpace(r.PostFormValue("display_name")), Profile: domain.ProfilePanel}
	if !u.stepUp(w, r, id, panelPath) {
		return
	}
	_, err := u.cfg.Accounts.CreatePrincipal(r.Context(), id, in)
	u.done(w, r, id, panelPath, err)
}

// panelOf is the account of the path, only if it is a panel: nothing here works
// on the account of a person.
func (u *UI) panelOf(w http.ResponseWriter, r *http.Request, id *domain.Identity) (domain.Principal, bool) {
	p, ok := u.principal(w, r, id)
	if ok && p.Profile != domain.ProfilePanel {
		u.fail(w, r, id, domain.ErrNotFound)
		ok = false
	}
	return p, ok
}

func (u *UI) panelPublish(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.panelOf(w, r, id)
	if !ok || !u.stepUp(w, r, id, panelPath) {
		return
	}
	ctx := r.Context()
	want := map[string]bool{} // "module:" or "module:id"
	for _, m := range r.PostForm["module"] {
		want[m+":"] = true
	}
	for _, v := range r.PostForm["record"] {
		want[v] = true
	}
	err := u.cfg.Modules.Within(ctx, id, "record_find", "device.publish", ops.Withdraw, func(c *ops.Call) error {
		a := panelAccount{P: p}
		if err := u.panelChoices(ctx, c, &a); err != nil {
			return err
		}
		// Only what the form offered is changed; publications made elsewhere stay.
		change := func(choice panelChoice, module, object string) error {
			switch wanted := want[module+":"+object]; {
			case wanted && !choice.On:
				return core.Publish(ctx, c, p.ID, module, object)
			case !wanted && choice.On:
				return core.Unpublish(ctx, c, p.ID, module, object)
			}
			return nil
		}
		for _, m := range a.Modules {
			if err := change(m, m.Value, ""); err != nil {
				return err
			}
		}
		for _, x := range a.Records {
			module, object, _ := strings.Cut(x.Value, ":")
			if err := change(x, module, object); err != nil {
				return err
			}
		}
		return nil
	})
	u.done(w, r, id, panelPath, err)
}

func (u *UI) panelToken(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.panelOf(w, r, id)
	if !ok || !u.stepUp(w, r, id, panelPath) {
		return
	}
	token, _, err := u.cfg.Accounts.CreatePAT(r.Context(), id, p.Name, "Home Assistant")
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.panelShow(w, r, id, token, p.DisplayName)
}

func (u *UI) panelRevoke(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	p, ok := u.panelOf(w, r, id)
	if !ok {
		return
	}
	rows, err := u.connectionRows(r.Context(), id, p.Name)
	if err == nil {
		if slices.ContainsFunc(rows, func(c connectionRow) bool { return c.ID == r.PathValue("id") }) {
			err = u.cfg.Accounts.RevokeConnection(r.Context(), id, r.PathValue("id"))
		} else {
			err = domain.ErrNotFound
		}
	}
	u.done(w, r, id, panelPath, err)
}
