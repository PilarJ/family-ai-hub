package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const clientName = "Family AI Hub"

// client picks how the Hub introduces itself: the owner's registration, then a
// client ID metadata document, then dynamic registration.
func (s *Service) client(ctx context.Context, server *serverRow, d *oauth.Discovery, redirect string) (*oauth.ClientInfo, error) {
	var stored secret
	if server.client != nil {
		var err error
		if stored, err = s.open(server.client, "server", server.ID); err != nil {
			// Sealed with another key: register again, or the owner adds the
			// server with his client once more.
			slog.WarnContext(ctx, "stored client registration cannot be opened", "server_id", server.ID, "err", err)
			stored = secret{}
		}
	}
	keep := func(v secret) error {
		sealed, err := s.seal(v, "server", server.ID)
		if err != nil {
			return err
		}
		// Not over a client stored since this one was read.
		_, err = s.pool.Exec(ctx, `UPDATE mcp_servers SET client_sealed=$2 WHERE id=$1 AND client_sealed IS NOT DISTINCT FROM $3`,
			server.ID, sealed, server.client)
		return err
	}
	public := s.publicURL()
	switch {
	case stored.Manual:
		// The owner's secret belongs to one authorization server: the first.
		// One statement: two links cannot bind two of them.
		tag, err := s.pool.Exec(ctx, `UPDATE mcp_servers SET client_issuer=$2 WHERE id=$1
			AND (client_issuer IS NULL OR client_issuer=$2)`, server.ID, d.Issuer)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, domain.ErrStateConflict.WithMessage(i18n.T("Server nově odkazuje na jiný přihlašovací server. Přidejte ho znovu."))
		}
		return stored.Client, nil
	case d.ClientIDMetadataSupported && public != "":
		return &oauth.ClientInfo{ClientID: public + ClientMetadataPath, AuthMethod: "none"}, nil
	case stored.Client != nil && stored.Issuer == d.Issuer && stored.RedirectURI == redirect:
		return stored.Client, nil
	case d.RegistrationEndpoint == "":
		return nil, ErrNoRegistration
	}
	info, err := s.gw.Register(ctx, gwapi.RegisterRequest{Target: s.target(ctx, server), RegisterRequest: oauth.RegisterRequest{
		Issuer: d.Issuer, RedirectURI: redirect, ClientName: clientName, Scope: strings.Join(d.Scopes, " ")}})
	if err != nil {
		return nil, gatewayError(err)
	}
	return info, keep(secret{Client: info, Issuer: d.Issuer, RedirectURI: redirect})
}

func stateHash(state string) []byte {
	sum := sha256.Sum256([]byte(state))
	return sum[:]
}

// StartLink returns the address to send the member's browser to. The sign-in can
// be finished only by the same member in the same session, once.
func (s *Service) StartLink(ctx context.Context, actor *domain.Identity, serverID string) (string, error) {
	server, principal, err := s.mayConnect(ctx, actor, serverID)
	if err != nil {
		return "", err
	}
	if server.Auth != gwapi.AuthOAuth {
		return "", domain.ErrInvalid.WithMessage(i18n.T("Tento server se nepřipojuje přihlášením."))
	}
	base, err := s.base(ctx)
	if err != nil {
		return "", err
	}
	redirect := base + CallbackPath
	d, err := s.gw.Discover(ctx, gwapi.DiscoverRequest{Target: s.target(ctx, server), AllowWiderResource: server.AllowWiderResource})
	if err != nil {
		return "", gatewayError(err)
	}
	info, err := s.client(ctx, server, d, redirect)
	if err != nil {
		return "", err
	}
	state := oauth.NewState()
	verifier, challenge := oauth.NewPKCE()
	hash := stateHash(state)
	sealed, err := s.seal(secret{Verifier: verifier, Issuer: d.Issuer, Resource: d.Resource, Scope: strings.Join(d.Scopes, " "),
		RedirectURI: redirect, Client: info}, "state", hex.EncodeToString(hash))
	if err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_oauth_states WHERE expires_at<now()`); err != nil {
		return "", err
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO mcp_oauth_states(state_hash,connection_id,principal_id,server_id,household,sealed,expires_at)
		VALUES($1,$2,$3,$4,$5,$6,now()+interval '10 minutes')`, hash, actor.ConnectionID, actor.Principal.ID, server.ID,
		principal == nil, sealed); err != nil {
		return "", err
	}
	return oauth.AuthorizationURL(oauth.AuthRequest{Endpoint: d.AuthorizationEndpoint, ClientID: info.ClientID,
		RedirectURI: redirect, State: state, Challenge: challenge, Resource: d.Resource, Scopes: d.Scopes})
}

// Callback holds the query parameters of the redirect back to the Hub.
type Callback struct{ State, Code, Iss, Error string }

// FinishLink trades the code for tokens and returns the id of the server.
func (s *Service) FinishLink(ctx context.Context, actor *domain.Identity, cb Callback) (string, error) {
	if err := person(actor); err != nil {
		return "", err
	}
	hash := stateHash(cb.State)
	var serverID string
	var household bool
	var sealed []byte
	err := s.pool.QueryRow(ctx, `DELETE FROM mcp_oauth_states WHERE state_hash=$1 AND connection_id=$2 AND principal_id=$3
		AND expires_at>now() RETURNING server_id::text, household, sealed`,
		hash, actor.ConnectionID, actor.Principal.ID).Scan(&serverID, &household, &sealed)
	if err == pgx.ErrNoRows {
		return "", domain.ErrNotFound.WithMessage(i18n.T("Toto připojení už neplatí. Začněte znovu."))
	}
	if err != nil {
		return "", err
	}
	if cb.Error != "" || cb.Code == "" {
		return serverID, ErrLinkRefused
	}
	v, err := s.open(sealed, "state", hex.EncodeToString(hash))
	if err != nil {
		return serverID, err
	}
	server, principal, err := s.mayConnect(ctx, actor, serverID)
	if err != nil {
		return serverID, err
	}
	if household != (principal == nil) {
		return serverID, domain.ErrStateConflict
	}
	token, err := s.gw.Exchange(ctx, gwapi.ExchangeRequest{Target: s.target(ctx, server), ExchangeRequest: oauth.ExchangeRequest{
		Issuer: v.Issuer, Client: *v.Client, Code: cb.Code, Verifier: v.Verifier, RedirectURI: v.RedirectURI,
		Resource: v.Resource, Iss: cb.Iss}})
	if err != nil {
		s.audit(ctx, actor, "mcp.account.connect", "mcp_server", serverID, err)
		// A refused code is no expired sign-in: there was none yet.
		if failed := gatewayError(err); failed != ErrNeedsReconnect {
			return serverID, failed
		}
		return serverID, ErrLinkFailed
	}
	err = s.store(ctx, server, principal, secret{Access: token.AccessToken, Refresh: token.RefreshToken, Issuer: v.Issuer,
		Resource: v.Resource, Scope: v.Scope, Client: v.Client}, expiry(token.ExpiresIn))
	s.audit(ctx, actor, "mcp.account.connect", "mcp_server", serverID, err)
	return serverID, err
}

// ClientMetadata serves the client ID metadata document (public listener).
func (s *Service) ClientMetadata(w http.ResponseWriter, r *http.Request) {
	base, err := s.base(r.Context())
	public := s.publicURL()
	if err != nil || base == "" || public == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"client_id": public + ClientMetadataPath, "client_name": clientName, "client_uri": public,
		"redirect_uris": []string{base + CallbackPath}, "grant_types": []string{"authorization_code", "refresh_token"},
		"response_types": []string{"code"}, "token_endpoint_auth_method": "none",
	})
}
