package web

// What a member does about other MCP servers: link own accounts, choose what
// each AI client is offered, and confirm orders.

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"familyhub/internal/connect"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
	"familyhub/internal/ui"
)

type offeredView struct {
	Connection connectionRow
	Servers    []connect.ConnectionServer
}

type mcpAccountsView struct {
	signIn
	Accounts []connect.Account
	Offered  []offeredView

	Unrevoked []connect.Unrevoked
}

const accountsPath = "/connections/mcp"

func (u *UI) showAccounts(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string) {
	ctx := r.Context()
	v := mcpAccountsView{signIn: u.signInState(r, id, accountsPath, "")}
	var err error
	if v.Unrevoked, err = u.cfg.MCP.Unrevoked(ctx, id); err != nil {
		u.fail(w, r, id, err)
		return
	}
	if v.Accounts, err = u.cfg.MCP.MyAccounts(ctx, id); err != nil {
		u.fail(w, r, id, err)
		return
	}
	rows, err := u.connectionRows(ctx, id, id.Principal.Name)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	for _, c := range rows {
		if c.Kind == domain.ConnSession {
			continue
		}
		servers, err := u.cfg.MCP.ConnectionServers(ctx, id, c.ID)
		if err != nil {
			u.fail(w, r, id, err)
			return
		}
		if len(servers) > 0 {
			v.Offered = append(v.Offered, offeredView{c, servers})
		}
	}
	u.renderProblem(w, r, id, status, "mcp_accounts", i18n.T("Servery pro AI"), "connections", problem, v)
}

func (u *UI) mcpAccounts(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showAccounts(w, r, id, http.StatusOK, "")
}

// accountDone goes back to the accounts, with the reason when it failed.
func (u *UI) accountDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error, msg string) {
	if err != nil {
		u.refused(w, r, id, err, func(status int, message string) { u.showAccounts(w, r, id, status, message) })
		return
	}
	redirect(w, r, accountsPath+"?msg="+msg)
}

func (u *UI) mcpSecret(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	bad := func(p string) { u.showAccounts(w, r, id, http.StatusBadRequest, p) }
	if !u.confirmed(w, r, id, u.signInState(r, id, accountsPath, ""), bad) {
		return
	}
	u.accountDone(w, r, id, u.cfg.MCP.SetSecret(r.Context(), id, r.PathValue("id"), r.PostFormValue("secret")), "mcp_linked")
}

func (u *UI) mcpLink(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.stepUp(w, r, id, accountsPath) {
		return
	}
	to, err := u.cfg.MCP.StartLink(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.accountDone(w, r, id, err, "")
		return
	}
	redirect(w, r, to)
}

func (u *UI) mcpCallback(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	q := r.URL.Query()
	_, err := u.cfg.MCP.FinishLink(r.Context(), id, connect.Callback{State: q.Get("state"), Code: q.Get("code"),
		Iss: q.Get("iss"), Error: q.Get("error")})
	u.accountDone(w, r, id, err, "mcp_linked")
}

func (u *UI) mcpDisconnect(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	if !u.stepUp(w, r, id, accountsPath) {
		return
	}
	u.accountDone(w, r, id, u.cfg.MCP.Disconnect(r.Context(), id, r.PathValue("id")), "changed")
}

// mcpOffered sets which servers one AI connection gets: of those on the page
// (server), the ticked ones (offered).
func (u *UI) mcpOffered(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	connectionID := r.PathValue("id")
	current, err := u.cfg.MCP.ConnectionServers(r.Context(), id, connectionID)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	if !u.stepUp(w, r, id, accountsPath) {
		return
	}
	for _, s := range current {
		want := slices.Contains(r.PostForm["offered"], s.ServerID)
		if !slices.Contains(r.PostForm["server"], s.ServerID) || want == s.Offered {
			continue
		}
		if err := u.cfg.MCP.SetOffered(r.Context(), id, connectionID, s.ServerID, want); err != nil {
			u.accountDone(w, r, id, err, "")
			return
		}
	}
	redirect(w, r, accountsPath+"?msg=saved")
}

// ---- confirmations ----

var confirmationStates = map[string]struct{ Label, Tone, Words string }{
	"waiting":   {i18n.T("čeká"), "warn", i18n.T("Zatím se nic neodeslalo.")},
	"executing": {i18n.T("odesílá se"), "warn", i18n.T("Objednávka se právě odesílá. Neodesílejte ji znovu, stránka se obnovuje sama.")},
	"done":      {i18n.T("odesláno"), "good", i18n.T("Odesláno. Server odpověděl níže; objednávku si zkontrolujte i u něj.")},
	"failed":    {i18n.T("nepovedlo se"), "bad", i18n.T("Server objednávku odmítl nebo se ji nepodařilo odeslat.")},
	"rejected":  {i18n.T("zamítnuto"), "", i18n.T("Zamítnuto. Nic se neodeslalo.")},
	"canceled":  {i18n.T("zrušeno"), "", i18n.T("Zrušeno: mezitím se změnila objednávka, nástroj, účet nebo oprávnění. Nic se neodeslalo.")},
	"expired":   {i18n.T("vypršelo"), "", i18n.T("Na potvrzení bylo 15 minut a uplynuly. Nic se neodeslalo.")},
	"unknown": {i18n.T("výsledek neznámý"), "bad", i18n.T("Nevíme, jestli objednávka prošla: spojení skončilo dřív, než přišla odpověď. ") +
		i18n.T("Hub ji sám neopakuje. Než ji zadáte znovu, zkontrolujte ji přímo v e-shopu nebo na serveru.")},
}

type confirmationRow struct {
	connect.Confirmation
	Label, Tone, Words string
}

func confirmationRowOf(c connect.Confirmation) confirmationRow {
	s := confirmationStates[c.State]
	return confirmationRow{c, s.Label, s.Tone, s.Words}
}

// waiting counts the orders this person should decide now.
func (u *UI) waiting(r *http.Request, id *domain.Identity) int {
	if !u.mcpOn(r.Context()) || !isPerson(id.Principal) {
		return 0
	}
	n, err := u.cfg.MCP.Undecided(r.Context(), id)
	if err != nil {
		return 0 // the badge only; the page itself reports the error
	}
	return n
}

func confirmationsLabel(n int) string { return i18n.T("Potvrzení (") + strconv.Itoa(n) + ")" }

func (u *UI) mcpConfirmationsSlash(w http.ResponseWriter, r *http.Request, _ *domain.Identity) {
	redirect(w, r, "/connections/mcp/confirmations")
}

func (u *UI) mcpConfirmations(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	list, err := u.cfg.MCP.Confirmations(r.Context(), id)
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	rows := make([]confirmationRow, len(list))
	for i, c := range list {
		rows[i] = confirmationRowOf(c)
	}
	u.render(w, r, id, http.StatusOK, "mcp_confirmations", i18n.T("Potvrzení objednávek"), "confirmations",
		confirmationsView{rows, onlyThisComputer(u.cfg.BaseURL)})
}

type confirmationsView struct {
	Rows      []confirmationRow
	LocalOnly bool // only the computer running the Hub reaches these pages
}

type confirmationView struct {
	LocalOnly         bool
	C                 confirmationRow
	Arguments, Result string
	SignInAgain       string // address that brings a fresh sign-in
	// Unconfirmed: back from the external provider, which did not say that
	// the person had just signed in.
	Unconfirmed bool
	// The same order that may already have gone through.
	EarlierLabel, EarlierResult string
}

func (u *UI) showConfirmation(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, problem string, signInAgain bool) {
	c, err := u.cfg.MCP.Confirmation(r.Context(), id, r.PathValue("id"))
	if err != nil {
		u.fail(w, r, id, err)
		return
	}
	v := confirmationView{LocalOnly: onlyThisComputer(u.cfg.BaseURL), C: confirmationRowOf(*c), Arguments: indented([]byte(c.Arguments), invisible.Show), Result: shown(c.Result)}
	if c.Earlier != nil {
		v.EarlierLabel, v.EarlierResult = confirmationStates[c.Earlier.State].Label, shown(c.Earlier.Result)
	}
	if c.State == "waiting" && c.CanDecide && r.Method == http.MethodGet {
		signed := u.signInState(r, id, "", "")
		if signed.External && signed.TriedAgain {
			v.Unconfirmed = errors.Is(u.cfg.MCP.Fresh(r.Context(), id), connect.ErrReauth)
		}
	}
	if signInAgain {
		back := connect.ConfirmationPath + c.ID
		if signed := u.signInState(r, id, back, ""); signed.External {
			v.SignInAgain = string(signed.Reauth())
		} else {
			v.SignInAgain = "/oauth/login?return_to=" + url.QueryEscape(back)
		}
	}
	p := u.page(r, id, i18n.T("Potvrzení objednávky"), "confirmations", problem, v)
	if c.State == "executing" && r.Method == http.MethodGet {
		p.Refresh = 5
	}
	ui.Render(w, u.pages["mcp_confirmation"], status, p)
}

func (u *UI) mcpConfirmation(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.showConfirmation(w, r, id, http.StatusOK, "", false)
}

func (u *UI) confirmationDone(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error) {
	if err == nil {
		redirect(w, r, connect.ConfirmationPath+r.PathValue("id"))
		return
	}
	again := domain.AsError(err).Code == connect.ErrReauth.Code
	u.refused(w, r, id, err, func(status int, message string) { u.showConfirmation(w, r, id, status, message, again) })
}

func (u *UI) mcpConfirm(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	_, err := u.cfg.MCP.Confirm(r.Context(), id, r.PathValue("id"), r.PostFormValue("hash"), r.PostFormValue("again") == "1")
	u.confirmationDone(w, r, id, err)
}

func (u *UI) mcpReject(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
	u.confirmationDone(w, r, id, u.cfg.MCP.Reject(r.Context(), id, r.PathValue("id")))
}
