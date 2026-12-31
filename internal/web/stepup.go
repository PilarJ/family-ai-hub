package web

// A change of logins or rights asks who is there: the password, or a fresh
// sign-in at the external provider. A forgotten or stolen session is not enough.

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

type stepView struct {
	signIn
	Action string
	Fields []field // what was chosen, sent again with the confirmation
}

// stepUp tells whether the change in this POST may happen. Otherwise it has
// shown the page that asks; back is where the person came from.
func (u *UI) stepUp(w http.ResponseWriter, r *http.Request, id *domain.Identity, back string) bool {
	_ = r.ParseForm() // a handler may not have read any field yet
	command := "./hub admin"
	if strings.Contains(r.URL.Path, "/mcp") {
		command = "" // no terminal command does this
	}
	v := stepView{signIn: u.signInState(r, id, back, command), Action: r.URL.Path}
	for _, name := range slices.Sorted(maps.Keys(r.PostForm)) {
		if name != "password" {
			for _, value := range r.PostForm[name] {
				v.Fields = append(v.Fields, field{name, value})
			}
		}
	}
	ask := func(status int, problem string) {
		u.renderProblem(w, r, id, status, "stepup", i18n.T("Potvrďte, že jste to vy"), "", problem, v)
	}
	if (v.External && !v.Recent) || (!v.External && r.PostFormValue("password") == "") {
		ask(http.StatusOK, "")
		return false
	}
	return u.confirmed(w, r, id, v.signIn, func(problem string) { ask(http.StatusBadRequest, problem) })
}

func (u *UI) changePassword(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	problem := func(message string) { u.fail(w, r, id, domain.ErrInvalid.WithMessage(message)) }
	next := r.PostFormValue("new")
	switch {
	case u.signInState(r, id, "/connections", "").External:
		problem(i18n.T("Tento účet se přihlašuje externím účtem a heslo v Hubu nemá."))
		return
	case utf8.RuneCountInString(next) < minPassword:
		problem(i18n.T("Heslo musí mít aspoň 12 znaků."))
		return
	case next != r.PostFormValue("again"):
		problem(i18n.T("Hesla se neshodují."))
		return
	}
	err := u.cfg.ChangePassword(r.Context(), id, r.PostFormValue("password"), next)
	if err != nil && domain.AsError(err).Code == domain.ErrUnauthorized.Code {
		problem(i18n.T("Staré heslo nesouhlasí."))
		return
	}
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	redirect(w, r, "/connections?msg=password")
}
