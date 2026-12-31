package oauth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/ui"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const (
	oidcCookie = "oidc"
	oidcTTL    = 10 * time.Minute
)

// localPath returns returnTo if it is a path on this server, otherwise "/".
func localPath(returnTo string) string {
	// Browsers drop tabs and newlines and read "\" as "/", so either could turn
	// a path into an address of another host.
	if len(returnTo) > maxReturnTo || !strings.HasPrefix(returnTo, "/") || strings.HasPrefix(returnTo, "//") ||
		strings.ContainsFunc(returnTo, func(r rune) bool { return r < 0x20 || r == 0x7f || r == '\\' }) {
		return "/"
	}
	u, err := url.Parse(returnTo)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}
	return returnTo
}

func (s *Server) showLogin(w http.ResponseWriter, status int, returnTo, name, message string) {
	data := map[string]any{"ReturnTo": returnTo, "Name": name, "OIDC": ""}
	if s.cfg.OIDC != nil {
		data["OIDC"] = "/oauth/oidc/start?return_to=" + url.QueryEscape(returnTo)
		data["OIDCName"] = s.cfg.OIDC.Name
		if s.cfg.OIDC.Name == "" {
			data["OIDCName"] = i18n.T("externí účet")
		}
	}
	s.render(w, loginPage, status, ui.Page{Title: i18n.T("Přihlášení"), Error: message, Data: data})
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	s.showLogin(w, http.StatusOK, localPath(r.URL.Query().Get("return_to")), "", "")
}

func (s *Server) loginSubmit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, domain.ErrInvalid)
		return
	}
	returnTo, name := localPath(r.PostForm.Get("return_to")), strings.TrimSpace(r.PostForm.Get("name"))
	if !s.loginLimit.allow(s.clientIP(r)) {
		s.showLogin(w, http.StatusTooManyRequests, returnTo, name, domain.ErrRateLimited.Message)
		return
	}
	token, _, err := s.cfg.Identity.Login(r.Context(), name, r.PostForm.Get("password"), s.cfg.Audience)
	if errors.Is(err, domain.ErrUnauthorized) || errors.Is(err, domain.ErrRateLimited) {
		e := domain.AsError(err)
		s.showLogin(w, e.Status, returnTo, name, e.Message)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.startSession(r.Context(), w, r, token)
	http.Redirect(w, r, returnTo, http.StatusSeeOther)
}

// ---- external OpenID Connect issuer ----

// OIDCInviteURL is the path on which an invite can be accepted with the
// external issuer, or "" when none is configured.
func (s *Server) OIDCInviteURL(inviteToken string) string {
	if s.cfg.OIDC == nil {
		return ""
	}
	return "/oauth/oidc/invite/" + url.PathEscape(inviteToken)
}

var errNoOIDC = domain.ErrNotFound.WithMessage(i18n.T("Externí přihlášení není nastavené."))

// provider discovers the issuer on first use, so that an unreachable issuer
// does not stop the hub from starting.
func (s *Server) provider(ctx context.Context) (*oidc.Provider, *oauth2.Config, error) {
	if s.cfg.OIDC == nil {
		return nil, nil, errNoOIDC
	}
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.oidcProvider == nil {
		// The provider keeps this context for fetching keys later.
		p, err := oidc.NewProvider(oidc.ClientContext(context.WithoutCancel(ctx), &http.Client{Timeout: 10 * time.Second}), s.cfg.OIDC.Issuer)
		if err != nil {
			slog.ErrorContext(ctx, "OIDC discovery failed", "err", err)
			return nil, nil, domain.ErrUnavailable.WithMessage(i18n.T("Externí přihlášení je teď nedostupné."))
		}
		s.oidcProvider = p
	}
	return s.oidcProvider, &oauth2.Config{
		ClientID: s.cfg.OIDC.ClientID, ClientSecret: s.cfg.OIDC.ClientSecret,
		Endpoint: s.oidcProvider.Endpoint(), RedirectURL: s.base + "/oauth/oidc/callback",
		Scopes: []string{oidc.ScopeOpenID},
	}, nil
}

// startOIDC redirects to the issuer. State and nonce are random, the state is
// bound to this browser by a cookie and can be redeemed once.
func (s *Server) startOIDC(w http.ResponseWriter, r *http.Request, returnTo string, inviteHash []byte, extra ...oauth2.AuthCodeOption) {
	ctx := r.Context()
	if !s.loginLimit.allow(s.clientIP(r)) {
		s.fail(w, r, domain.ErrRateLimited)
		return
	}
	_, conf, err := s.provider(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	state, browser, nonce, verifier := identity.NewToken(""), identity.NewToken(""), identity.NewToken(""), oauth2.GenerateVerifier()
	if _, err := s.cfg.Pool.Exec(ctx, `DELETE FROM oidc_logins WHERE expires_at<now()`); err != nil {
		s.fail(w, r, err)
		return
	}
	if _, err := s.cfg.Pool.Exec(ctx, `INSERT INTO oidc_logins(state_hash,browser_hash,nonce,pkce_verifier,return_to,invite_hash,audience,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,now()+make_interval(secs => $8))`,
		identity.HashToken(state), identity.HashToken(browser), nonce, verifier, returnTo, inviteHash,
		string(s.cfg.Audience), oidcTTL.Seconds()); err != nil {
		s.fail(w, r, err)
		return
	}
	s.setCookie(w, oidcCookie, browser, int(oidcTTL.Seconds()))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, conf.AuthCodeURL(state, append(extra, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier))...), http.StatusSeeOther)
}

func (s *Server) oidcStart(w http.ResponseWriter, r *http.Request) {
	var extra []oauth2.AuthCodeOption
	if r.URL.Query().Get("reauth") != "" {
		// Ask the provider for the credentials again, not for a silent answer.
		extra = []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0")}
	}
	s.startOIDC(w, r, localPath(r.URL.Query().Get("return_to")), nil, extra...)
}

// The invite page asks for a click, so that following a link alone never
// connects an external account to somebody's invite.
func (s *Server) oidcInviteForm(w http.ResponseWriter, r *http.Request) {
	if s.cfg.OIDC == nil {
		s.fail(w, r, errNoOIDC)
		return
	}
	p, err := s.cfg.Identity.InviteInfo(r.Context(), r.PathValue("token"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	name := s.cfg.OIDC.Name
	if name == "" {
		name = i18n.T("externí účet")
	}
	resets, err := s.cfg.Identity.InviteResetsAccess(r.Context(), r.PathValue("token"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, invitePage, http.StatusOK, ui.Page{Title: i18n.T("Přijmout pozvánku"), Data: map[string]any{
		"Resets": resets, "Account": p.DisplayName, "OIDCName": name, "Action": s.OIDCInviteURL(r.PathValue("token")),
	}})
}

func (s *Server) oidcInviteStart(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	if _, err := s.cfg.Identity.InviteInfo(r.Context(), token); err != nil {
		s.fail(w, r, err)
		return
	}
	s.startOIDC(w, r, "/", identity.HashToken(token))
}

var errOIDCLogin = domain.ErrUnauthorized.WithMessage(i18n.T("Přihlášení u externího poskytovatele se nezdařilo. Zkuste to znovu."))

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) {
	ctx, q := r.Context(), r.URL.Query()
	var browser string
	if c, err := r.Cookie(s.cookieName(oidcCookie)); err == nil {
		browser = c.Value
	}
	var nonce, verifier, returnTo string
	var inviteHash []byte
	err := s.cfg.Pool.QueryRow(ctx, `DELETE FROM oidc_logins WHERE state_hash=$1 AND browser_hash=$2 AND audience=$3 AND expires_at>now()
		RETURNING nonce, pkce_verifier, return_to, invite_hash`,
		identity.HashToken(q.Get("state")), identity.HashToken(browser), string(s.cfg.Audience)).
		Scan(&nonce, &verifier, &returnTo, &inviteHash)
	if errors.Is(err, pgx.ErrNoRows) {
		s.fail(w, r, errOIDCLogin)
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.setCookie(w, oidcCookie, "", -1)
	provider, conf, err := s.provider(ctx)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		s.fail(w, r, errOIDCLogin)
		return
	}
	exchangeCtx := oidc.ClientContext(ctx, &http.Client{Timeout: 10 * time.Second})
	tok, err := conf.Exchange(exchangeCtx, q.Get("code"), oauth2.VerifierOption(verifier))
	if err != nil {
		// The error may repeat the provider's response; keep it out of the log.
		slog.WarnContext(ctx, "OIDC code exchange failed")
		s.fail(w, r, errOIDCLogin)
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idToken, err := provider.Verifier(&oidc.Config{ClientID: s.cfg.OIDC.ClientID}).Verify(exchangeCtx, raw)
	if err != nil || idToken.Nonce != nonce || idToken.Subject == "" {
		s.fail(w, r, errOIDCLogin)
		return
	}
	var session string
	if inviteHash != nil {
		session, _, err = s.cfg.Identity.AcceptInviteExternal(ctx, inviteHash, idToken.Issuer, idToken.Subject, s.cfg.Audience)
	} else {
		session, _, err = s.cfg.Identity.LoginExternal(ctx, idToken.Issuer, idToken.Subject, s.cfg.Audience)
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	// The session counts as signing in just now only when the provider says the
	// person entered their credentials recently (auth_time, which it must send
	// when asked with max_age). Without it a silent answer looks the same.
	var claims struct {
		AuthTime int64 `json:"auth_time"`
	}
	if err := idToken.Claims(&claims); err != nil {
		s.fail(w, r, errOIDCLogin)
		return
	}
	if claims.AuthTime == 0 || time.Since(time.Unix(claims.AuthTime, 0)) > identity.RecentSignIn {
		if err := s.cfg.Identity.MarkStaleSignIn(ctx, session); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	s.startSession(ctx, w, r, session)
	http.Redirect(w, r, localPath(returnTo), http.StatusSeeOther)
}
