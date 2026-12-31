package web

// Connections to other calendars, for the owner.

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"familyhub/internal/calendar/calsync"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

func (u *UI) connectionRoutes(on func(string, handler)) {
	owner := func(pattern string, h handler) {
		on(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if u.need(w, r, id, isOwner(id)) {
				h(w, r, id)
			}
		})
	}
	owner("GET /calendar/connections", u.connectionsPage)
	owner("POST /calendar/connections", u.connectionAdd)
	owner("GET /calendar/connections/{id}", u.accountPage)
	owner("POST /calendar/connections/{id}/choose", u.accountChoose)
	owner("POST /calendar/connections/{id}/google", u.googleStart)
	owner("POST /calendar/connections/{id}/password", u.accountPassword)
	owner("POST /calendar/connections/{id}/remove", u.accountRemove)
	owner("GET /calendar/google", u.googleReturn)
	owner("POST /calendar/google", u.googleFinish)
	owner("POST /calendar/bindings/{id}/write", u.bindingWrite)
	owner("POST /calendar/bindings/{id}/sync", u.bindingSync)
	owner("POST /calendar/bindings/{id}/remove", u.bindingRemove)
	owner("GET /calendar/conflicts", u.conflictsPage)
	owner("POST /calendar/conflicts/{id}", u.conflictResolve)
}

func (u *UI) sync() calsync.Service { return calsync.Service{Runner: u.cfg.Modules} }

var providerLabels = map[string]string{calsync.CalDAV: "CalDAV (iCloud, Nextcloud)", calsync.Google: i18n.T("Google Kalendář"), calsync.ICS: i18n.T("Odběr ICS (jen čtení)")}

type bindingRow struct {
	calsync.Binding
	Last, Direction string
}

type calendarLinksView struct {
	signIn
	Accounts  []calsync.Account
	Bindings  []bindingRow
	Labels    map[string]string
	Conflicts int
}

func (u *UI) connectionsPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	accounts, bindings, err := u.sync().Status(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := calendarLinksView{signIn: u.signInState(r, id, "/calendar/connections", ""), Accounts: accounts, Labels: providerLabels}
	_, loc := u.familyNow()
	for _, b := range bindings {
		row := bindingRow{Binding: b, Last: i18n.T("zatím nikdy"), Direction: i18n.T("jen čtení do Hubu")}
		if b.LastSuccess != nil {
			row.Last = b.LastSuccess.In(loc).Format(i18n.T("2. 1. 2006 15:04"))
		}
		if b.Write {
			row.Direction = i18n.T("oběma směry")
		}
		v.Conflicts += b.Conflicts
		v.Bindings = append(v.Bindings, row)
	}
	u.render(w, r, id, http.StatusOK, "calendar_connections", i18n.T("Připojené kalendáře"), domain.ModCalendar, v)
}

// secretFields must never come back in a page that asks for the password.
var secretFields = []string{"url", "remote_password", "client_secret"}

func (u *UI) connectionAdd(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	in := calsync.NewAccount{Provider: r.PostFormValue("provider"), Name: formText(r, "name"), URL: formText(r, "url"),
		User: formText(r, "user"), Password: r.PostFormValue("remote_password"), ClientID: formText(r, "client_id"),
		ClientSecret: formText(r, "client_secret"), AllowPrivate: r.PostFormValue("private") == "1", RequestID: r.PostFormValue("request_id")}
	for _, name := range secretFields {
		r.PostForm.Del(name)
		r.Form.Del(name)
	}
	if !u.stepUp(w, r, id, "/calendar/connections") {
		return
	}
	account, err := u.sync().Connect(r.Context(), id, in)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/calendar/connections/"+url.PathEscape(account))
}

type accountView struct {
	Account  calsync.Account
	Label    string
	Remotes  []calsync.Remote
	Spaces   []spaceOption
	Problem  string
	Callback string
}

func (u *UI) googleCallback() string {
	return strings.TrimRight(u.cfg.BaseURL, "/") + "/calendar/google"
}

func (u *UI) accountPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	account, remotes, err := u.sync().Remotes(r.Context(), id, r.PathValue("id"))
	if account.ID == "" {
		u.fail(w, r, id, err)
		return
	}
	v := accountView{Account: account, Label: providerLabels[account.Provider], Remotes: remotes, Callback: u.googleCallback(),
		Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() })}
	if err != nil {
		v.Problem = domain.AsError(err).Message
	}
	u.render(w, r, id, http.StatusOK, "calendar_account", account.Name, domain.ModCalendar, v)
}

func (u *UI) accountChoose(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	ref, name, _ := strings.Cut(r.PostFormValue("remote"), "\n")
	past, _ := strconv.Atoi(r.PostFormValue("past"))
	future, _ := strconv.Atoi(r.PostFormValue("future"))
	err := u.sync().Choose(r.Context(), id, r.PathValue("id"), calsync.Remote{Ref: ref, Name: strings.TrimSpace(name)},
		r.PostFormValue("space"), past, future)
	u.done(w, r, id, "/calendar/connections", err)
}

// accountPassword stores a new password; the page it leads to tries it.
func (u *UI) accountPassword(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	account := r.PathValue("id")
	u.done(w, r, id, "/calendar/connections/"+url.PathEscape(account),
		u.sync().SetPassword(r.Context(), id, account, r.PostFormValue("remote_password")))
}

func (u *UI) accountRemove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if r.PostFormValue("sure") != "1" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Odpojení potvrďte zaškrtnutím.")))
		return
	}
	u.done(w, r, id, "/calendar/connections", u.sync().Remove(r.Context(), id, r.PathValue("id")))
}

func (u *UI) googleStart(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	account := r.PathValue("id")
	to, err := u.sync().AuthURL(r.Context(), id, account, u.googleCallback(), account+"."+u.seal(id, "calendar.google", account))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, to)
}

type googleView struct{ Code, State string }

// googleReturn only shows a button: a GET from outside changes nothing.
func (u *UI) googleReturn(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	if q.Get("code") == "" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Google přístup nevydal. Zkuste přihlášení znovu.")))
		return
	}
	u.render(w, r, id, http.StatusOK, "calendar_google", i18n.T("Dokončit připojení Google"), domain.ModCalendar, googleView{q.Get("code"), q.Get("state")})
}

func (u *UI) googleFinish(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	account, seal, _ := strings.Cut(r.PostFormValue("state"), ".")
	if seal != u.seal(id, "calendar.google", account) {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Přihlášení do Googlu vypršelo. Začněte znovu.")))
		return
	}
	err := u.sync().SignIn(r.Context(), id, account, r.PostFormValue("code"), u.googleCallback())
	u.done(w, r, id, "/calendar/connections/"+url.PathEscape(account), err)
}

func (u *UI) bindingWrite(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	write := r.PostFormValue("write") == "1"
	if write && !u.stepUp(w, r, id, "/calendar/connections") {
		return
	}
	u.done(w, r, id, "/calendar/connections", u.sync().SetWrite(r.Context(), id, r.PathValue("id"), write))
}

// bindingSync reports the outcome on the status page, also a failure.
func (u *UI) bindingSync(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_ = u.sync().Sync(r.Context(), r.PathValue("id"))
	redirect(w, r, "/calendar/connections")
}

func (u *UI) bindingRemove(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.done(w, r, id, "/calendar/connections", u.sync().Unbind(r.Context(), id, r.PathValue("id")))
}

func (u *UI) conflictsPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := u.sync().Conflicts(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "calendar_conflicts", i18n.T("Sporné události"), domain.ModCalendar, list)
}

func (u *UI) conflictResolve(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	keep := r.PostFormValue("keep")
	if keep != "hub" && keep != "remote" {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Vyberte, která verze má platit.")))
		return
	}
	u.done(w, r, id, "/calendar/conflicts", u.sync().Resolve(r.Context(), id, r.PathValue("id"), keep == "hub", r.PostFormValue("seen")))
}
