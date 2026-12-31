package web

// Connections to other calendars: every grown-up has their own, the owner of the
// installation manages all. Whose an account is, is asked by calsync.

import (
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"familyhub/internal/calendar/calsync"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
)

func (u *UI) connectionRoutes(on func(string, handler)) {
	adult := func(pattern string, h handler) {
		on(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if u.need(w, r, id, calsync.MayConnect(id)) {
				h(w, r, id)
			}
		})
	}
	adult("GET /calendar/connections", u.connectionsPage)
	adult("POST /calendar/connections", u.connectionAdd)
	adult("GET /calendar/connections/{id}", u.accountPage)
	adult("POST /calendar/connections/{id}/choose", u.accountChoose)
	adult("POST /calendar/connections/{id}/google", u.googleStart)
	adult("POST /calendar/connections/{id}/password", u.accountPassword)
	adult("POST /calendar/connections/{id}/remove", u.accountRemove)
	adult("GET /calendar/google", u.googleReturn)
	adult("POST /calendar/google", u.googleFinish)
	adult("POST /calendar/bindings/{id}/write", u.bindingWrite)
	adult("POST /calendar/bindings/{id}/sync", u.bindingSync)
	adult("POST /calendar/bindings/{id}/remove", u.bindingRemove)
	adult("GET /calendar/conflicts", u.conflictsPage)
	adult("POST /calendar/conflicts/{id}", u.conflictResolve)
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
	Owner     bool // of the installation: may reach a server in the home network
	Client    bool // signing in to Google needs no client of one's own
}

func (u *UI) connectionsPage(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	accounts, bindings, err := u.sync().Status(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	client, err := u.sync().HasGoogleClient(r.Context(), id)
	if err != nil {
		client = false // unreadable is as good as none: it can be entered again
	}
	v := calendarLinksView{signIn: u.signInState(r, id, "/calendar/connections", ""), Accounts: accounts, Labels: providerLabels,
		Owner: isOwner(id), Client: client}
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
	Remotes  []remoteRow
	Free     bool // something is left to be chosen
	Spaces   []spaceOption
	People   []option
	Problem  string
	Callback string
	Owner    bool
}

// remoteRow is one offered calendar; Bound is the connection it already has.
type remoteRow struct {
	calsync.Remote
	Bound *calsync.Binding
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
	v := accountView{Account: account, Label: providerLabels[account.Provider], Callback: u.googleCallback(), Owner: isOwner(id),
		Spaces: spaces(id, func(a domain.Access) bool { return a.CanWrite() })}
	if err != nil {
		v.Problem = domain.AsError(err).Message
	}
	_, bindings, err := u.sync().Status(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, x := range remotes {
		row := remoteRow{Remote: x}
		for i, b := range bindings {
			if b.AccountID == account.ID && b.Ref == x.Ref {
				row.Bound = &bindings[i]
			}
		}
		v.Free = v.Free || row.Bound == nil
		v.Remotes = append(v.Remotes, row)
	}
	if v.People, err = u.calendarPeople(r, id, ""); err != nil {
		u.fail(w, r, id, err)
		return
	}
	u.render(w, r, id, http.StatusOK, "calendar_account", account.Name, domain.ModCalendar, v)
}

// calendarPeople are those a calendar of the space may belong to; without a
// space, of any space the person writes to.
func (u *UI) calendarPeople(r *http.Request, id *domain.Identity, spaceID string) ([]option, error) {
	var out []option
	err := u.cfg.Modules.Within(r.Context(), id, "calendar_list", "", ops.Read, func(c *ops.Call) error {
		for _, a := range c.ID.Access {
			if spaceID != "" && a.Space.ID != spaceID || spaceID == "" && !a.CanWrite() {
				continue
			}
			people, err := core.Readers(r.Context(), c, a.Space.ID)
			if err != nil {
				return err
			}
			for _, p := range people {
				if o := (option{p.Name, p.Display}); !slices.Contains(out, o) {
					out = append(out, o)
				}
			}
		}
		return nil
	})
	return out, err
}

// accountChoose connects the ticked calendars at once. What the account offers
// and where it may write is asked again: the form only says which.
func (u *UI) accountChoose(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_ = r.ParseForm()
	page := "/calendar/connections/" + url.PathEscape(r.PathValue("id"))
	account, remotes, err := u.sync().Remotes(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	var list []calsync.Choice
	write := false
	for _, x := range remotes {
		if !slices.Contains(r.PostForm["pick"], x.Ref) {
			continue
		}
		choice := calsync.Choice{Remote: x, Space: r.PostFormValue("space " + x.Ref), Person: r.PostFormValue("person " + x.Ref),
			Write: r.PostFormValue("mode "+x.Ref) == "write"}
		write = write || choice.Write
		list = append(list, choice)
	}
	if len(list) == 0 || len(list) != len(r.PostForm["pick"]) {
		u.fail(w, r, id, domain.ErrInvalid.WithMessage(i18n.T("Zaškrtněte aspoň jeden kalendář z nabídky. Když se nabídka mezitím změnila, otevřete stránku účtu znovu.")))
		return
	}
	if write && !u.stepUp(w, r, id, page) {
		return
	}
	past, _ := strconv.Atoi(r.PostFormValue("past"))
	future, _ := strconv.Atoi(r.PostFormValue("future"))
	u.done(w, r, id, "/calendar/connections", u.sync().ChooseAll(r.Context(), id, account.ID, list, past, future))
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
	err := u.sync().SyncNow(r.Context(), id, r.PathValue("id"))
	if err != nil && (domain.AsError(err).Code == domain.ErrNotFound.Code || domain.AsError(err).Code == domain.ErrForbidden.Code) {
		u.fail(w, r, id, err)
		return
	}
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
