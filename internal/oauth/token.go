package oauth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/identity"

	"github.com/jackc/pgx/v5"
)

const (
	accessTTL  = time.Hour
	refreshTTL = 60 * 24 * time.Hour
	// refreshGrace tolerates a client that sends the same refresh token a
	// second time, in parallel or because the answer got lost. The repeat
	// replaces what the first call issued; anything further means a leak.
	refreshGrace = 30 * time.Second
)

// clientRequest reads the form and authenticates the client. It writes the
// error response itself.
func (s *Server) clientRequest(w http.ResponseWriter, r *http.Request) (client, bool) {
	var c client
	if !s.tokenLimit.allow(s.clientIP(r)) {
		w.Header().Set("Retry-After", "5")
		oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many requests")
		return c, false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/x-www-form-urlencoded" {
		oauthError(w, http.StatusBadRequest, "invalid_request", "form encoding is required")
		return c, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "unreadable form")
		return c, false
	}
	for _, v := range r.PostForm {
		if len(v) > 1 {
			oauthError(w, http.StatusBadRequest, "invalid_request", "repeated parameter")
			return c, false
		}
	}
	id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	user, pass, basic := r.BasicAuth()
	if basic {
		u, err1 := url.QueryUnescape(user)
		p, err2 := url.QueryUnescape(pass)
		if err1 != nil || err2 != nil || (id != "" && id != u) {
			oauthError(w, http.StatusBadRequest, "invalid_request", "conflicting client credentials")
			return c, false
		}
		id, secret = u, p
	}
	c, err := s.storedClient(r.Context(), id)
	if err != nil && !errors.Is(err, errUnknownClient) {
		internalError(w, r, err)
		return c, false
	}
	if err != nil || (c.static() && subtle.ConstantTimeCompare(identity.HashToken(secret), c.SecretHash) != 1) {
		if basic {
			w.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
		}
		oauthError(w, http.StatusUnauthorized, "invalid_client", "client authentication failed")
		return c, false
	}
	return c, true
}

type grant struct {
	access, refresh, scope string
}

// protocolError is a refusal that is reported to the client. It is returned
// next to a nil transaction error, so that the revocation or consumption that
// led to it is committed.
type protocolError struct{ code, description string }

var errGrant = &protocolError{"invalid_grant", "the grant is invalid, expired or revoked"}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	c, ok := s.clientRequest(w, r)
	if !ok {
		return
	}
	var g grant
	var refused *protocolError
	var err error
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		g, refused, err = s.exchangeCode(r.Context(), c, r.PostForm)
	case "refresh_token":
		g, refused, err = s.rotate(r.Context(), c, r.PostForm)
	default:
		refused = &protocolError{"unsupported_grant_type", "unsupported grant type"}
	}
	switch {
	case err != nil:
		internalError(w, r, err)
	case refused != nil:
		oauthError(w, http.StatusBadRequest, refused.code, refused.description)
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"access_token": g.access, "token_type": "Bearer", "expires_in": int(accessTTL.Seconds()),
			"refresh_token": g.refresh, "scope": g.scope,
		})
	}
}

// issueTokens creates a token pair; parent is the hash of the refresh token it
// was exchanged for, nil for an authorization code.
func issueTokens(ctx context.Context, tx pgx.Tx, connectionID, scope string, parent []byte) (grant, error) {
	g := grant{identity.NewToken("huba_"), identity.NewToken("hubr_"), scope}
	_, err := tx.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind,expires_at,parent_hash) VALUES
		($1,$3,'access',now()+make_interval(secs => $4),$6), ($2,$3,'refresh',now()+make_interval(secs => $5),$6)`,
		identity.HashToken(g.access), identity.HashToken(g.refresh), connectionID, accessTTL.Seconds(), refreshTTL.Seconds(), parent)
	return g, err
}

// revokeReused disconnects a connection whose one-time credential came twice.
func revokeReused(ctx context.Context, tx pgx.Tx, connectionID, principalID, op string) error {
	if _, err := tx.Exec(ctx, `UPDATE connections SET revoked_at=coalesce(revoked_at,now()) WHERE id=$1`, connectionID); err != nil {
		return err
	}
	who := &domain.Identity{Principal: domain.Principal{ID: principalID}}
	return audit.Write(ctx, tx, who, op, "connection", connectionID, domain.ErrUnauthorized.Code)
}

func (s *Server) exchangeCode(ctx context.Context, c client, form url.Values) (g grant, refused *protocolError, err error) {
	hash := identity.HashToken(form.Get("code"))
	err = pgx.BeginFunc(ctx, s.cfg.Pool, func(tx pgx.Tx) error {
		// A credential used twice disconnects the connection.
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		var clientID, principalID, redirectURI, challenge, resource, scope, audience string
		var expired, used bool
		var connectionID *string
		err := tx.QueryRow(ctx, `SELECT client_id, principal_id::text, redirect_uri, code_challenge, resource, scope, audience,
				expires_at<=now(), used_at IS NOT NULL, connection_id::text
			FROM oauth_codes WHERE code_hash=$1 FOR UPDATE`, hash).
			Scan(&clientID, &principalID, &redirectURI, &challenge, &resource, &scope, &audience, &expired, &used, &connectionID)
		if errors.Is(err, pgx.ErrNoRows) {
			refused = errGrant
			return nil
		}
		if err != nil {
			return err
		}
		if clientID != c.ID || audience != string(s.cfg.Audience) {
			refused = errGrant
			return nil
		}
		if used {
			refused = errGrant
			if connectionID != nil {
				return revokeReused(ctx, tx, *connectionID, principalID, "oauth.code_reuse")
			}
			return nil
		}
		// From here on the code is spent, whatever the outcome.
		if _, err := tx.Exec(ctx, `UPDATE oauth_codes SET used_at=now() WHERE code_hash=$1`, hash); err != nil {
			return err
		}
		verifier := form.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		if expired || form.Get("redirect_uri") != redirectURI || len(verifier) < 43 || len(verifier) > 128 ||
			subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) != 1 {
			refused = errGrant
			return nil
		}
		if !s.validResource(form.Get("resource")) {
			refused = &protocolError{"invalid_target", "unknown resource"}
			return nil
		}
		var active bool
		if err := tx.QueryRow(ctx, `SELECT status='active' FROM principals WHERE id=$1 FOR SHARE`, principalID).Scan(&active); err != nil {
			return err
		}
		if !active {
			refused = errGrant
			return nil
		}
		var connID string
		if err := tx.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_id,client_name,audience,resource,scope)
			VALUES($1,'oauth',$2,$3,$4,$5,$6) RETURNING id::text`,
			principalID, c.ID, c.Name, audience, resource, scope).Scan(&connID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE oauth_codes SET connection_id=$2 WHERE code_hash=$1`, hash, connID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE oauth_clients SET last_used_at=now() WHERE id=$1`, c.ID); err != nil {
			return err
		}
		if g, err = issueTokens(ctx, tx, connID, scope, nil); err != nil {
			return err
		}
		who := &domain.Identity{Principal: domain.Principal{ID: principalID}, ConnectionID: connID}
		return audit.Write(ctx, tx, who, "oauth.token", "connection", connID, "ok")
	})
	return g, refused, err
}

func (s *Server) rotate(ctx context.Context, c client, form url.Values) (g grant, refused *protocolError, err error) {
	hash := identity.HashToken(form.Get("refresh_token"))
	err = pgx.BeginFunc(ctx, s.cfg.Pool, func(tx pgx.Tx) error {
		// A credential used twice disconnects the connection.
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		var connID, principalID, scope string
		var clientID *string
		var usable, late, used, replayed, invalidated bool
		err := tx.QueryRow(ctx, `SELECT c.id::text, c.principal_id::text, c.scope, c.client_id,
				t.expires_at>now() AND c.revoked_at IS NULL AND c.audience=$2 AND p.status='active',
				coalesce(t.used_at < now()-make_interval(secs => $3), false), t.used_at IS NOT NULL,
				t.replayed_at IS NOT NULL, t.invalidated_at IS NOT NULL
			FROM tokens t JOIN connections c ON c.id=t.connection_id JOIN principals p ON p.id=c.principal_id
			WHERE t.token_hash=$1 AND t.kind='refresh' FOR UPDATE OF t`,
			hash, string(s.cfg.Audience), refreshGrace.Seconds()).
			Scan(&connID, &principalID, &scope, &clientID, &usable, &late, &used, &replayed, &invalidated)
		if errors.Is(err, pgx.ErrNoRows) {
			refused = errGrant
			return nil
		}
		if err != nil {
			return err
		}
		if clientID == nil || *clientID != c.ID || !usable {
			refused = errGrant
			return nil
		}
		reused := invalidated || late || replayed
		if used && !reused {
			// Locking the children waits for a rotation of them in progress,
			// which would otherwise survive as a second branch.
			rows, err := tx.Query(ctx, `SELECT used_at IS NOT NULL FROM tokens
				WHERE parent_hash=$1 AND kind='refresh' FOR UPDATE`, hash)
			if err != nil {
				return err
			}
			childUsed, err := pgx.CollectRows(rows, pgx.RowTo[bool])
			if err != nil {
				return err
			}
			reused = slices.Contains(childUsed, true)
		}
		if reused {
			refused = errGrant
			return revokeReused(ctx, tx, connID, principalID, "oauth.refresh_reuse")
		}
		if !s.validResource(form.Get("resource")) {
			refused = &protocolError{"invalid_target", "unknown resource"}
			return nil
		}
		if !used {
			if _, err := tx.Exec(ctx, `UPDATE tokens SET used_at=now() WHERE token_hash=$1`, hash); err != nil {
				return err
			}
		} else {
			// The replaced refresh token is kept, so that its use is noticed.
			for _, q := range []string{
				`UPDATE tokens SET replayed_at=now() WHERE token_hash=$1`,
				`UPDATE tokens SET invalidated_at=now() WHERE parent_hash=$1 AND kind='refresh'`,
				`DELETE FROM tokens WHERE parent_hash=$1 AND kind='access'`,
			} {
				if _, err := tx.Exec(ctx, q, hash); err != nil {
					return err
				}
			}
		}
		// Spent refresh tokens stay until they expire so that reuse is noticed.
		if _, err := tx.Exec(ctx, `DELETE FROM tokens WHERE connection_id=$1 AND expires_at<=now()`, connID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE oauth_clients SET last_used_at=now() WHERE id=$1`, c.ID); err != nil {
			return err
		}
		g, err = issueTokens(ctx, tx, connID, scope, hash)
		return err
	})
	return g, refused, err
}

// revoke implements RFC 7009. Either token of a connection disconnects it.
func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	c, ok := s.clientRequest(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	err := pgx.BeginFunc(ctx, s.cfg.Pool, func(tx pgx.Tx) error {
		var connID, principalID string
		err := tx.QueryRow(ctx, `UPDATE connections c SET revoked_at=now() FROM tokens t
			WHERE t.connection_id=c.id AND t.token_hash=$1 AND c.client_id=$2 AND c.audience=$3 AND c.revoked_at IS NULL
			RETURNING c.id::text, c.principal_id::text`,
			identity.HashToken(r.PostForm.Get("token")), c.ID, string(s.cfg.Audience)).Scan(&connID, &principalID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		who := &domain.Identity{Principal: domain.Principal{ID: principalID}, ConnectionID: connID}
		return audit.Write(ctx, tx, who, "connection.revoke", "connection", connID, "ok")
	})
	if err != nil {
		internalError(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}
