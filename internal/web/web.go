// Package web is the Czech management and approval UI of the private listener.
// It renders what the domain services allow; authorization lives in them, the
// checks here only keep controls a caller cannot use off the screen.
package web

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"familyhub/internal/audit"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
	"familyhub/internal/settings"
	"familyhub/internal/ui"
)

//go:embed templates
var templateFS embed.FS

const (
	maxFormBytes   = 256 << 10
	maxUploadBytes = domain.MaxAttachmentBytes + 64<<10
	maxFilesBytes  = 3*core.MaxFileBytes + 64<<10 // a few photographs at once
	minPassword    = 12
)

// Sessions is the browser login together with per-request verification of the
// session token; *identity.Service implements both.
type Sessions interface {
	domain.Authenticator
	domain.Sessions
}

type Config struct {
	Accounts domain.Accounts
	Sessions Sessions
	Memories domain.Memories
	Tasks    domain.Tasks
	Nodes    domain.NodeAdmin
	Home     domain.Home
	// Pool is used for the audit list and connector check results.
	Pool          audit.Execer
	SecureCookies bool
	Demo          bool
	Version       string

	// The session cookie belongs to package oauth, which provides these.
	SessionToken func(*http.Request) string
	SetSession   func(w http.ResponseWriter, token string, secure bool)
	ClearSession func(w http.ResponseWriter, secure bool)
	// OIDCInviteURL is set when an external identity provider is configured.
	OIDCInviteURL func(inviteToken string) string

	// Settings turns on the owner's settings pages; the rest belongs to them.
	Settings         settings.Dir
	HomeAdmin        HomeAdmin
	BaseURL          string // of this listener, for the commands shown
	CertFile         string // its TLS certificate, for the fingerprint to compare; empty = none
	TunnelStatusFile string
	PanelCertFile    string // certificate of the panel gate; empty = none
	VerifyPassword   func(ctx context.Context, id *domain.Identity, password string) error
	ChangePassword   func(ctx context.Context, id *domain.Identity, old, next string) error
	// ExternalSignIn reports an account without a password and whether the
	// session was signed in just now; see identity.Service.
	ExternalSignIn func(ctx context.Context, id *domain.Identity) (external, recent bool, err error)
	// Parts tells which optional parts are on; nil means all.
	Parts func(ctx context.Context) domain.Parts
	// CheckPublic asks the running public service to confirm that it serves the address.
	CheckPublic func(ctx context.Context, publicURL string) error
	// Modules are the operations of the family modules; nil turns their pages off.
	Modules *ops.Runner
	// MCP serves other MCP servers; nil where no gateway is configured.
	MCP MCP
}

type UI struct {
	cfg   Config
	pages map[string]*template.Template
	key   []byte // signs confirmation steps; a restart only asks to confirm again
	// saving serialises changes of the entity list.
	saving sync.Mutex
}

var pageNames = []string{
	"message", "invite", "memories", "memory_new", "memory", "conflict", "delete", "share", "confirm",
	"tasks", "task_new", "task", "publish", "approve", "home", "connections", "token",
	"privacy", "audit", "admin", "principal", "invite_link",
	"settings", "settings_home", "settings_entities", "settings_remote", "settings_update", "settings_parts", "search", "stepup",
	"mcp", "mcp_add", "mcp_app", "mcp_server", "mcp_accounts", "mcp_confirmations", "mcp_confirmation",
	"today", "all", "settings_modules", "panel_settings",
}

func New(cfg Config) *UI {
	u := &UI{cfg: cfg, pages: map[string]*template.Template{}, key: make([]byte, 32)}
	_, _ = rand.Read(u.key) // never fails
	for _, name := range pageNames {
		t := ui.Parse(templateFS, "templates/"+name+".html", funcs)
		ui.Add(t, templateFS, "templates/partials.html")
		u.pages[name] = t
	}
	u.parseModules(u.pages, templateFS)
	return u
}

var funcs = template.FuncMap{
	// requestKey is the hidden field of a form that creates or adds something:
	// sent twice, it does so once. Each form of each page gets its own.
	"requestKey": func() template.HTML {
		return template.HTML(`<input type="hidden" name="request_id" value="web-` + rand.Text() + `">`)
	},
	"privateLabel": func() string { return privateLabel },
	"unitName":     func(unit string, quantity int) string { return lists.UnitName(unit, float64(quantity)) },
	"stateLabel":   func(s string) string { return label(stateLabels, domain.TaskState(s)) },
	"stateTone": func(s string) string {
		switch domain.TaskState(s) {
		case domain.StateVerified:
			return "good"
		case domain.StateFailed, domain.StateRollbackRequired:
			return "bad"
		case domain.StateAwaitingApproval, domain.StateManualDeploy:
			return "warn"
		}
		return ""
	},
}

type handler func(w http.ResponseWriter, r *http.Request, id *domain.Identity)

func (u *UI) Routes(mux *http.ServeMux) {
	protect := http.NewCrossOriginProtection()
	protect.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.fail(w, r, nil, domain.ErrForbidden.WithMessage(i18n.T("Požadavek přišel z jiné stránky, proto jsme ho odmítli.")))
	}))
	handle := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, protect.Handler(h)) }
	auth := func(pattern string, h handler) { handle(pattern, u.authed(h)) }

	auth("GET /{$}", func(w http.ResponseWriter, r *http.Request, _ *domain.Identity) {
		if u.cfg.Modules != nil {
			redirect(w, r, "/today")
			return
		}
		redirect(w, r, "/memories")
	})
	handle("GET /login", func(w http.ResponseWriter, r *http.Request) { redirect(w, r, "/oauth/login?return_to=%2F") })
	handle("POST /logout", u.logout)
	handle("GET /invite/{token}", u.invite)
	handle("POST /invite/{token}", u.acceptInvite)

	auth("GET /memories", u.memoryList)
	auth("GET /memories/new", u.memoryNew)
	auth("POST /memories", u.memoryCreate)
	auth("GET /memories/{id}", u.memoryDetail)
	auth("POST /memories/{id}", u.memoryUpdate)
	auth("GET /memories/{id}/delete", u.memoryDeletePage)
	auth("POST /memories/{id}/delete", u.memoryDelete)
	auth("GET /memories/{id}/share", u.sharePage)
	auth("POST /memories/{id}/share", u.share)
	auth("POST /memories/{id}/voice", u.memoryVoice)
	auth("POST /memories/{id}/decide", u.memoryDecide)
	auth("POST /memories/{id}/attachments", u.attachmentAdd)
	auth("GET /attachments/{id}", u.attachmentGet)

	auth("GET /tasks", u.taskList)
	auth("GET /tasks/new", u.taskNew)
	auth("POST /tasks", u.taskCreate)
	auth("GET /tasks/{id}", u.taskDetail)
	auth("POST /tasks/{id}/cancel", u.taskCancel)
	auth("POST /tasks/{id}/resolve", u.taskResolve)
	auth("GET /tasks/{id}/publish", u.publishPage)
	auth("POST /tasks/{id}/publish", u.publish)
	auth("GET /approve/{token}", u.approvePage)
	auth("POST /approve/{token}", u.approve)

	auth("GET /search", u.searchPage)
	auth("POST /search", u.searchSubmit)
	auth("POST /search/save", u.searchSave)
	auth("GET /home", u.homePage)
	auth("GET /connections", u.connections)
	auth("GET /connections/{id}/revoke", u.revokePage)
	auth("POST /connections/{id}/revoke", u.revoke)
	auth("POST /connections/token", u.createToken)
	auth("POST /account/password", u.changePassword)
	auth("GET /privacy", u.privacy)
	auth("POST /privacy/consent", u.consent)
	auth("GET /audit", u.auditOwn)

	admin := func(pattern string, h handler) {
		auth(pattern, func(w http.ResponseWriter, r *http.Request, id *domain.Identity) {
			if !id.Principal.IsOwner || id.Principal.Profile != domain.ProfileAdult {
				u.fail(w, r, id, domain.ErrForbidden)
				return
			}
			h(w, r, id)
		})
	}
	admin("GET /admin", u.adminPage)
	admin("POST /admin/principals", u.principalCreate)
	admin("GET /admin/principals/{name}", u.principalPage)
	admin("POST /admin/principals/{name}/status", u.principalStatus)
	admin("POST /admin/principals/{name}/tools", u.principalTools)
	admin("POST /admin/principals/{name}/invite", u.principalInvite)
	admin("POST /admin/principals/{name}/grant", u.principalGrant)
	admin("POST /admin/principals/{name}/connections/{id}/revoke", u.principalRevoke)
	if u.cfg.Modules != nil {
		u.moduleRoutes(auth)
	}
	u.settingsRoutes(auth)
	u.mcpRoutes(auth)
}

// authed admits only people logged in with a browser session and reads POST
// bodies within a size limit.
func (u *UI) authed(h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		login := func() {
			if wantsJSON(r) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": i18n.T("Přihlášení vypršelo.")})
				return
			}
			to := "/"
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				to = r.URL.Path
			}
			redirect(w, r, "/oauth/login?return_to="+url.QueryEscape(to))
		}
		token := u.cfg.SessionToken(r)
		if token == "" {
			login()
			return
		}
		id, err := u.cfg.Sessions.Authenticate(r.Context(), token, domain.AudiencePrivate)
		if errors.Is(err, domain.ErrUnauthorized) {
			u.cfg.ClearSession(w, u.cfg.SecureCookies)
			login()
			return
		}
		if err != nil {
			u.fail(w, r, nil, err)
			return
		}
		if id.ConnectionKind != domain.ConnSession {
			u.fail(w, r, nil, domain.ErrForbidden)
			return
		}
		if !isPerson(id.Principal) {
			u.cfg.ClearSession(w, u.cfg.SecureCookies)
			u.fail(w, r, nil, domain.ErrForbidden.WithMessage(i18n.T("Tento účet se do správy v prohlížeči nepřihlašuje.")))
			return
		}
		r = r.WithContext(domain.WithIdentity(r.Context(), id))
		if r.Method == http.MethodPost {
			limit, parse := int64(maxFormBytes), r.ParseForm
			if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				limit = maxUploadBytes
				if uploadPath(r.URL.Path) {
					limit = maxFilesBytes
					release, err := core.HoldUpload(r.Context())
					if err != nil {
						u.fail(w, r, id, err)
						return
					}
					defer release()
					_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Minute)) // it may have waited
				}
				// All in memory: the temporary directory of the container is there too, and smaller.
				parse = func() error { return r.ParseMultipartForm(limit) }
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if err := parse(); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					u.fail(w, r, id, domain.ErrTooLarge)
				} else {
					u.fail(w, r, id, domain.ErrInvalid)
				}
				return
			}
			// A browser sends line breaks as CR LF; stored texts have LF, and a
			// text saved as shown has to stay the same.
			for _, form := range []url.Values{r.Form, r.PostForm} {
				for _, values := range form {
					for i := range values {
						values[i] = strings.ReplaceAll(values[i], "\r\n", "\n")
					}
				}
			}
		}
		h(w, r, id)
	}
}

// isPerson excludes the shared microphone and service accounts.
func isPerson(p domain.Principal) bool {
	return p.Profile == domain.ProfileAdult || p.Profile == domain.ProfileChild
}

func redirect(w http.ResponseWriter, r *http.Request, to string) {
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, to, http.StatusSeeOther)
}

type menuItem struct{ Key, Href, Label string }

// menu has the first page, the main modules and the way to everything else. In
// the work realm and without modules it is the plain list.
func (u *UI) menu(r *http.Request, id *domain.Identity) []menuItem {
	base := u.baseMenu(r, id)
	if u.cfg.Modules == nil || id == nil {
		return base
	}
	m := []menuItem{{"today", "/today", i18n.T("Dnes")}}
	for _, mod := range u.modulesOn(r.Context(), id) {
		if mod.Main {
			label := mod.Label
			if mod.Badge != nil {
				if n := mod.Badge(u, r, id); n > 0 {
					label += " (" + strconv.Itoa(n) + ")"
				}
			}
			m = append(m, menuItem{mod.Key, mod.Href, label})
		}
	}
	for _, b := range base {
		if b.Key == "memories" || b.Key == "home" || b.Key == "confirmations" {
			m = append(m, b)
		}
	}
	return append(m, menuItem{"all", "/all", i18n.T("Vše")})
}

func (u *UI) baseMenu(r *http.Request, id *domain.Identity) []menuItem {
	if id == nil {
		return nil
	}
	var m []menuItem
	add := func(ok bool, key, label string) {
		if ok {
			m = append(m, menuItem{key, "/" + key, label})
		}
	}
	add(id.CanUseTool(domain.ToolMemorySearch), "memories", i18n.T("Paměť"))
	tasks := i18n.T("Úkoly")
	if u.cfg.Modules != nil {
		tasks = i18n.T("Práce pro agenty") // the tasks of people are a module
	}
	add(id.CanUseTool(domain.ToolTaskList), "tasks", tasks)
	add(id.CanUseTool(domain.ToolHomeRead) && u.parts(r.Context()).Home, "home", i18n.T("Domácnost"))
	add(true, "connections", i18n.T("Připojení"))
	if n := u.waiting(r, id); n > 0 {
		m = append(m, menuItem{"confirmations", "/connections/mcp/confirmations", confirmationsLabel(n)})
	}
	add(true, "privacy", i18n.T("Soukromí"))
	add(isOwner(id), "admin", i18n.T("Správa"))
	add(u.settingsEnabled() && isOwner(id), "settings", i18n.T("Nastavení"))
	return m
}

type view struct {
	Menu   []menuItem
	V      any
	Search *searchBox // nil where there is no box
}

// Flash messages are picked by code so that no content ever travels in a URL.
var flashes = map[string]string{
	"password":        i18n.T("Heslo je změněné. Jiná přihlášení v prohlížečích jsme odhlásili; aplikace a tokeny zůstávají."),
	"saved":           i18n.T("Uloženo."),
	"mcp_off":         i18n.T("Servery pro AI jsou vypnuté, jejich nástroje zmizely a čekající objednávky jsou zrušené. Kontejnery zastaví pomocník na počítači s Hubem, až bude zase k dispozici; hned je zastavíte příkazem ./hub apps off."),
	"mcp_off_company": i18n.T("Servery pro AI jsou vypnuté, jejich nástroje zmizely a čekající objednávky jsou zrušené. Kontejnery zastaví pomocník na počítači s Hubem, až bude zase k dispozici; hned je zastavíte příkazem ./hub apps off. Firemní část zůstala beze změny, tu přepíná jen běžící pomocník."),
	"proposed":        i18n.T("Návrh uložen. Rodiče ho musí potvrdit."),
	"shared":          i18n.T("Nový záznam s vybraným textem je uložen. Původní poznámka se nezměnila."),
	"deleted":         i18n.T("Poznámka je smazána."),
	"accepted":        i18n.T("Návrh je přijat."),
	"discarded":       i18n.T("Návrh je zahozen."),
	"attached":        i18n.T("Příloha je nahrána."),
	"created":         i18n.T("Úkol je založen."),
	"cancelled":       i18n.T("Úkol je zrušen."),
	"approved":        i18n.T("Schváleno. Nasazení provede samostatný proces."),
	"rejected":        i18n.T("Návrh je zamítnut. Nic se nezměnilo."),
	"resolved":        i18n.T("Obnova je zaznamenána."),
	"published":       i18n.T("Shrnutí je zveřejněno v rodinném prostoru."),
	"revoked":         i18n.T("Připojení je odvoláno."),
	"changed":         i18n.T("Změna je uložena."),

	"ha_saved":            i18n.T("Home Assistant je připojen. Teď vyberte, co smí Hub číst."),
	"ha_removed":          i18n.T("Home Assistant je odpojen."),
	"ha_saved_unsynced":   i18n.T("Připojení je uložené a platí. Pomocnou kopii tokenu se zatím nepodařilo zapsat; služba to bude zkoušet znovu."),
	"ha_removed_unsynced": i18n.T("Home Assistant je odpojen. Zápis na disk se nepodařilo potvrdit; po restartu počítače zkontrolujte, že zůstal odpojený."),
	"tunnel_on":           i18n.T("Vzdálený přístup se zapíná."),
	"tunnel_token":        i18n.T("Nový token je uložen."),
	"tunnel_off":          i18n.T("Vzdálený přístup je vypnutý a token smazán. Tunel můžete zrušit i v Cloudflare."),

	"mcp_added":     i18n.T("Server je přidaný. Teď vyzkoušejte spojení, ať načteme jeho nástroje."),
	"mcp_tested":    i18n.T("Nástroje jsme načetli. Nové a změněné čekají na vaše rozhodnutí."),
	"mcp_app_added": i18n.T("Aplikace se instaluje. Tahle stránka ukáže, jak to dopadlo."),
	"mcp_removed":   i18n.T("Server je odstraněný."),
	"mcp_linked":    i18n.T("Účet je připojený."),
}

func (u *UI) render(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, page, title, nav string, v any) {
	u.renderProblem(w, r, id, status, page, title, nav, "", v)
}

// renderProblem is render with a message about what went wrong.
func (u *UI) renderProblem(w http.ResponseWriter, r *http.Request, id *domain.Identity, status int, page, title, nav, problem string, v any) {
	ui.Render(w, u.pages[page], status, u.page(r, id, title, nav, problem, v))
}

func (u *UI) page(r *http.Request, id *domain.Identity, title, nav, problem string, v any) ui.Page {
	var menu []menuItem
	if id != nil {
		menu = u.menu(r, id)
	}
	p := ui.Page{Title: title, Nav: nav, Demo: u.cfg.Demo, Flash: flashes[r.URL.Query().Get("msg")], Error: problem, Data: view{Menu: menu, V: v}}
	if problem != "" {
		p.Flash = ""
	}
	if id != nil && (canSearch(id) || u.cfg.Modules != nil) {
		p.Data = view{Menu: menu, V: v, Search: &searchBox{CanSave: canKeep(id)}}
		p.Script = "/static/search.js"
	}
	if id != nil {
		p.User = id.Principal.DisplayName
		// The first pages the owner sees point at waiting updates.
		if (nav == "memories" || nav == "settings" || nav == "today") && u.settingsEnabled() && isOwner(id) && r.URL.Path != "/settings/update" {
			if text := u.banner(r.Context()); text != "" {
				p.Banner = &ui.Banner{Text: text, Href: "/settings/update", Link: i18n.T("Aktualizace")}
			}
		}
	}
	return p
}

func pageStatus(problem string) int {
	if problem != "" {
		return http.StatusBadRequest
	}
	return http.StatusOK
}

// fail shows any error as a friendly page with the matching status.
func (u *UI) fail(w http.ResponseWriter, r *http.Request, id *domain.Identity, err error) {
	e := domain.AsError(err)
	if e.Status >= http.StatusInternalServerError {
		slog.ErrorContext(r.Context(), "web", "route", r.Pattern, "correlation_id", domain.CorrelationFrom(r.Context()), "err", err)
	}
	if wantsJSON(r) {
		writeJSON(w, e.Status, map[string]string{"error": e.Message})
		return
	}
	titles := map[int]string{
		http.StatusForbidden:             i18n.T("Sem nemáte přístup"),
		http.StatusNotFound:              i18n.T("Nenalezeno"),
		http.StatusConflict:              i18n.T("To teď nejde"),
		http.StatusBadRequest:            i18n.T("Zkontrolujte zadání"),
		http.StatusRequestEntityTooLarge: i18n.T("Příliš velký obsah"),
		http.StatusTooManyRequests:       i18n.T("Zpomalte, prosím"),
	}
	title := titles[e.Status]
	if title == "" {
		title = i18n.T("Něco se nepovedlo")
	}
	u.render(w, r, id, e.Status, "message", title, "", e.Message)
}

// seal binds a confirmation to the person, the session and exactly what was on
// the screen, so the step that shows recipients cannot be skipped or reused.
func (u *UI) seal(id *domain.Identity, parts ...string) string {
	raw, _ := json.Marshal(append([]string{id.Principal.ID, id.ConnectionID}, parts...)) // strings cannot fail
	mac := hmac.New(sha256.New, u.key)
	mac.Write(raw)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (u *UI) sealed(r *http.Request, id *domain.Identity, parts ...string) bool {
	return hmac.Equal([]byte(r.PostFormValue("confirm")), []byte(u.seal(id, parts...)))
}

// formText normalises line endings so the same text compares equal across steps.
func formText(r *http.Request, name string) string {
	return strings.TrimSpace(strings.ReplaceAll(r.PostFormValue(name), "\r\n", "\n"))
}

// onlyChanged drops the arguments whose field still holds what the form showed.
// A field cannot always carry its stored value, such as a name with a comma in a
// list or a line break at the start of a text, and saving as shown must not
// rewrite it.
func onlyChanged(r *http.Request, args map[string]any, shown map[string]string) {
	for name, was := range shown {
		if formText(r, name) == strings.TrimSpace(strings.ReplaceAll(was, "\r\n", "\n")) {
			delete(args, name)
		}
	}
}

// oneLine is a stored value as a one-line input of a browser holds it.
func oneLine(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) }

// storedLine gives a one-line field back its stored value when it still holds
// it: an operation that needs the field cannot be left without it.
func storedLine(r *http.Request, args map[string]any, name, stored string) {
	if formText(r, name) == strings.TrimSpace(oneLine(stored)) {
		args[name] = stored
	}
}

// ticked is what a checkbox with the value 1 sends.
func ticked(on bool) string {
	if on {
		return "1"
	}
	return ""
}

func checkText(s string) error {
	switch {
	case s == "":
		return domain.ErrInvalid.WithMessage(i18n.T("Text nesmí být prázdný."))
	case utf8.RuneCountInString(s) > domain.MaxMemoryRunes:
		return domain.ErrTooLarge.WithMessage(i18n.T("Text je delší než 8000 znaků."))
	}
	return nil
}

func (u *UI) logout(w http.ResponseWriter, r *http.Request) {
	if token := u.cfg.SessionToken(r); token != "" {
		if err := u.cfg.Sessions.Logout(r.Context(), token); err != nil && !errors.Is(err, domain.ErrUnauthorized) {
			u.fail(w, r, nil, err)
			return
		}
	}
	u.cfg.ClearSession(w, u.cfg.SecureCookies)
	redirect(w, r, "/oauth/login?return_to=%2F")
}

type inviteView struct {
	Who              domain.Principal
	Action, External string
	Min              int
	Resets           bool // accepting recovers an account and disconnects everything
}

// inviteResetter is implemented by the identity service.
type inviteResetter interface {
	InviteResetsAccess(ctx context.Context, inviteToken string) (bool, error)
}

func (u *UI) inviteData(w http.ResponseWriter, r *http.Request) (inviteView, bool) {
	token := r.PathValue("token")
	who, err := u.cfg.Sessions.InviteInfo(r.Context(), token)
	if err != nil {
		if e := domain.AsError(err); e.Status < http.StatusInternalServerError {
			err = e.WithMessage(i18n.T("Pozvánka neplatí. Buď vypršela, nebo už byla použita. Požádejte správce o novou."))
		}
		u.fail(w, r, nil, err)
		return inviteView{}, false
	}
	if !isPerson(who) {
		u.fail(w, r, nil, domain.ErrForbidden.WithMessage(i18n.T("Tento účet se do správy v prohlížeči nepřihlašuje.")))
		return inviteView{}, false
	}
	v := inviteView{Who: who, Action: "/invite/" + url.PathEscape(token), Min: minPassword}
	if sessions, ok := u.cfg.Sessions.(inviteResetter); ok {
		if v.Resets, err = sessions.InviteResetsAccess(r.Context(), token); err != nil {
			u.fail(w, r, nil, err)
			return inviteView{}, false
		}
	}
	if u.cfg.OIDCInviteURL != nil {
		v.External = u.cfg.OIDCInviteURL(token)
	}
	return v, true
}

func (u *UI) invite(w http.ResponseWriter, r *http.Request) {
	if v, ok := u.inviteData(w, r); ok {
		u.render(w, r, nil, http.StatusOK, "invite", i18n.T("Vítejte v Hubu"), "", v)
	}
}

func (u *UI) acceptInvite(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	v, ok := u.inviteData(w, r)
	if !ok {
		return
	}
	password := r.PostFormValue("password")
	problem := ""
	switch {
	case utf8.RuneCountInString(password) < minPassword:
		problem = i18n.T("Heslo musí mít aspoň 12 znaků.")
	case password != r.PostFormValue("password2"):
		problem = i18n.T("Hesla se neshodují.")
	}
	if problem != "" {
		p := ui.Page{Title: i18n.T("Vítejte v Hubu"), Demo: u.cfg.Demo, Error: problem, Data: view{V: v}}
		ui.Render(w, u.pages["invite"], http.StatusBadRequest, p)
		return
	}
	token, _, err := u.cfg.Sessions.AcceptInvite(r.Context(), r.PathValue("token"), password, domain.AudiencePrivate)
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	u.cfg.SetSession(w, token, u.cfg.SecureCookies)
	redirect(w, r, "/")
}
