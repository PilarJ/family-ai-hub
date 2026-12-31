package oauth

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ui"
)

const (
	codeTTL        = 5 * time.Minute
	maxReturnTo    = 4096
	maxStateLength = 2048
)

var authParams = []string{"response_type", "client_id", "redirect_uri", "state", "code_challenge", "code_challenge_method", "resource", "scope"}

type authRequest struct {
	client      client
	redirectURI string
	state       string
	challenge   string
	scope       string
	params      url.Values // the request as repeated by the consent form
}

// parseAuthorization validates an authorization request. Problems with the
// client or the redirect URI are shown to the user; only once both are known to
// be good are errors sent back to the client. It writes the response itself and
// returns false when the request cannot continue.
func (s *Server) parseAuthorization(w http.ResponseWriter, r *http.Request, in url.Values, refetch bool) (authRequest, bool) {
	var a authRequest
	for _, p := range authParams {
		if len(in[p]) > 1 {
			s.fail(w, r, domain.ErrInvalid.WithMessage(i18n.T("Parametr požadavku je uveden vícekrát.")))
			return a, false
		}
	}
	var err error
	if id := in.Get("client_id"); refetch && isDocumentURL(id) {
		a.client, err = s.documentBackedClient(r.Context(), id)
	} else {
		a.client, err = s.storedClient(r.Context(), id)
	}
	if err != nil {
		s.fail(w, r, err)
		return a, false
	}
	a.redirectURI = in.Get("redirect_uri")
	if !s.redirectMatches(a.client, a.redirectURI) {
		s.fail(w, r, domain.ErrInvalid.WithMessage(i18n.T("Přesměrovací adresa aplikace není povolená.")))
		return a, false
	}
	a.state = in.Get("state")
	if len(a.state) > maxStateLength {
		s.fail(w, r, domain.ErrInvalid.WithMessage(i18n.T("Parametr state je příliš dlouhý.")))
		return a, false
	}
	a.challenge = in.Get("code_challenge")
	a.scope = grantedScope(in.Get("scope"))
	switch {
	case in.Get("response_type") != "code":
		s.redirectError(w, r, a, "unsupported_response_type", "only the code flow is supported")
	case in.Get("code_challenge_method") != "S256" || len(a.challenge) != 43:
		s.redirectError(w, r, a, "invalid_request", "PKCE with S256 is required")
	case !s.validResource(in.Get("resource")):
		s.redirectError(w, r, a, "invalid_target", "unknown resource")
	default:
		a.params = url.Values{}
		for _, p := range authParams {
			if v, ok := in[p]; ok {
				a.params[p] = v
			}
		}
		return a, true
	}
	return a, false
}

// validResource accepts an absent resource (Home Assistant sends none on some
// requests) or exactly this server's MCP endpoint.
func (s *Server) validResource(resource string) bool {
	return resource == "" || strings.TrimSuffix(resource, "/") == s.resource()
}

func grantedScope(requested string) string {
	var out []string
	for _, f := range strings.Fields(requested) {
		for _, known := range scopes {
			if f == known {
				out = append(out, f)
			}
		}
	}
	if len(out) == 0 {
		out = scopes
	}
	return strings.Join(out, " ")
}

// sendBack redirects to an already validated redirect URI.
func (s *Server) sendBack(w http.ResponseWriter, r *http.Request, a authRequest, add url.Values) {
	u, err := url.Parse(a.redirectURI)
	if err != nil {
		s.fail(w, r, domain.ErrInvalid)
		return
	}
	q := u.Query()
	for k := range add {
		q.Set(k, add.Get(k))
	}
	q.Set("iss", s.base)
	if a.state != "" {
		q.Set("state", a.state)
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, u.String(), http.StatusSeeOther)
}

func (s *Server) redirectError(w http.ResponseWriter, r *http.Request, a authRequest, code, description string) {
	s.sendBack(w, r, a, url.Values{"error": {code}, "error_description": {description}})
}

func toLogin(w http.ResponseWriter, r *http.Request, returnTo string) {
	http.Redirect(w, r, "/oauth/login?return_to="+url.QueryEscape(returnTo), http.StatusSeeOther)
}

type consentSpace struct{ Name, Right string }

var rightLabels = map[domain.Role]string{
	domain.RoleOwner: i18n.T("čtení i zápis"), domain.RoleParent: i18n.T("čtení i zápis"), domain.RoleHomeAdmin: i18n.T("čtení a návrhy změn domácnosti"),
	domain.RoleGuardian: i18n.T("čtení i zápis"), domain.RoleChildEditor: i18n.T("čtení i zápis"), domain.RoleChildReader: i18n.T("jen čtení"),
	domain.RoleHomeReader: i18n.T("jen čtení"), domain.RoleWorkReader: i18n.T("jen čtení"), domain.RoleMember: i18n.T("čtení a návrhy"),
	domain.RoleVoice: i18n.T("jen záznamy určené pro hlas"),
}

func (s *Server) authorizeForm(w http.ResponseWriter, r *http.Request) {
	// Log in first, so that anonymous callers cannot make the server fetch URLs.
	id, err := s.session(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if id == nil {
		if len(r.URL.RequestURI()) > maxReturnTo {
			s.fail(w, r, domain.ErrTooLarge)
			return
		}
		toLogin(w, r, r.URL.RequestURI())
		return
	}
	a, ok := s.parseAuthorization(w, r, r.URL.Query(), true)
	if !ok {
		return
	}
	s.showConsent(w, r, id, a, http.StatusOK, "")
}

// showConsent asks for the decision and for who is there: an application keeps
// its access long after the session, so the session alone is not enough.
func (s *Server) showConsent(w http.ResponseWriter, r *http.Request, id *domain.Identity, a authRequest, status int, problem string) {
	external, recent, err := s.cfg.Identity.ExternalSignIn(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	again := "/oauth/authorize?" + a.params.Encode()
	u, _ := url.Parse(a.redirectURI)
	host := u.Host
	if isLoopbackHost(u.Hostname()) {
		host += i18n.T(" (program na tomto zařízení)")
	}
	var spaces []consentSpace
	for _, acc := range id.Access {
		spaces = append(spaces, consentSpace{acc.Space.Name, rightLabels[acc.Role]})
	}
	hidden := map[string]string{"account": id.Principal.ID}
	for k := range a.params {
		hidden[k] = a.params.Get(k)
	}
	s.render(w, consentPage, status, ui.Page{Title: i18n.T("Povolit přístup"), Error: problem, Data: map[string]any{
		"Client": a.client.Name, "Verified": a.client.static(), "Host": host,
		"Account": id.Principal.DisplayName, "Login": id.Principal.Name, "Spaces": spaces, "Hidden": hidden,
		"Switch":   "/oauth/login?return_to=" + url.QueryEscape(again),
		"Password": !external && !recent, "Stale": external && !recent,
		"Reauth": "/oauth/oidc/start?reauth=1&return_to=" + url.QueryEscape(again),
	}})
}

func (s *Server) authorizeDecision(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, domain.ErrInvalid)
		return
	}
	id, err := s.session(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The decision must come from the account the page was shown to.
	if id == nil || id.Principal.ID != r.PostForm.Get("account") {
		s.fail(w, r, domain.ErrUnauthorized.WithMessage(i18n.T("Přihlášení se mezitím změnilo. Spusťte připojení v aplikaci znovu.")))
		return
	}
	a, ok := s.parseAuthorization(w, r, r.PostForm, false)
	if !ok {
		return
	}
	ctx := r.Context()
	if r.PostForm.Get("decision") != "allow" {
		audit.Denied(ctx, s.cfg.Pool, id, "oauth.consent", "oauth_client", a.client.ID, domain.ErrForbidden)
		s.redirectError(w, r, a, "access_denied", "the user denied access")
		return
	}
	if !s.confirmed(w, r, id, a) {
		return
	}
	code := identity.NewToken("hubc_")
	if _, err := s.cfg.Pool.Exec(ctx, `DELETE FROM oauth_codes WHERE expires_at < now() - interval '1 day'`); err != nil {
		s.fail(w, r, err)
		return
	}
	err = pgx.BeginFunc(ctx, s.cfg.Pool, func(tx pgx.Tx) error {
		if err := identity.HoldSession(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO oauth_codes(code_hash,client_id,principal_id,redirect_uri,code_challenge,resource,scope,audience,expires_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,now()+make_interval(secs => $9))`,
			identity.HashToken(code), a.client.ID, id.Principal.ID, a.redirectURI, a.challenge,
			s.resource(), a.scope, string(s.cfg.Audience), codeTTL.Seconds()); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "oauth.consent", "oauth_client", a.client.ID, "ok")
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.sendBack(w, r, a, url.Values{"code": {code}})
}

// confirmed checks the password, or the fresh external sign-in, before access
// is given. Wrong passwords count towards the same limits as wrong logins.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, id *domain.Identity, a authRequest) bool {
	external, recent, err := s.cfg.Identity.ExternalSignIn(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return false
	}
	password := r.PostForm.Get("password")
	switch {
	case recent:
		return true
	case external:
		s.showConsent(w, r, id, a, http.StatusBadRequest, i18n.T("Přihlaste se prosím znovu a přístup pak povolte."))
	case password == "":
		s.showConsent(w, r, id, a, http.StatusBadRequest, i18n.T("Zadejte své heslo do Hubu."))
	case !s.loginLimit.allow(s.clientIP(r)):
		s.showConsent(w, r, id, a, http.StatusTooManyRequests, domain.ErrRateLimited.Message)
	default:
		err := s.cfg.Identity.VerifyPassword(r.Context(), id, password, s.cfg.Audience)
		if err == nil {
			return true
		}
		if errors.Is(err, domain.ErrUnauthorized) {
			s.showConsent(w, r, id, a, http.StatusBadRequest, i18n.T("Heslo nesouhlasí."))
		} else if errors.Is(err, domain.ErrRateLimited) {
			s.showConsent(w, r, id, a, http.StatusTooManyRequests, domain.ErrRateLimited.Message)
		} else {
			s.fail(w, r, err)
		}
	}
	return false
}
