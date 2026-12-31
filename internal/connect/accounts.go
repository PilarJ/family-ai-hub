package connect

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

// Account is the state of one server for one member.
type Account struct {
	ServerID, Server, Auth string
	Household              bool // shared by the family; only the owner changes it
	CanManage              bool
	Connected              bool
	Status                 string // "" | connected | needs_reconnect
}

// mayUseServer: the owner, or a member with a right to one of its tools.
func (s *Service) mayUseServer(ctx context.Context, actor *domain.Identity, serverID string) error {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcp_grants g JOIN mcp_tools t ON t.id=g.tool_id
		WHERE g.principal_id=$1 AND t.server_id=$2)`, actor.Principal.ID, serverID).Scan(&ok)
	if err == nil && !ok && !actor.Principal.IsOwner {
		err = domain.ErrNotFound
	}
	return err
}

// mayConnect returns the server and whose account the actor manages there: nil
// for the household account.
func (s *Service) mayConnect(ctx context.Context, actor *domain.Identity, serverID string) (*serverRow, *string, error) {
	if err := person(actor); err != nil {
		return nil, nil, err
	}
	server, err := s.server(ctx, serverID)
	if err != nil {
		return nil, nil, err
	}
	// The key of a local app is the Hub's own.
	if server.Kind == gwapi.KindApp {
		return nil, nil, domain.ErrForbidden.WithMessage(i18n.T("Místní aplikace účet nemá."))
	}
	if server.AccountMode == "household" {
		if !actor.Principal.IsOwner {
			return nil, nil, domain.ErrForbidden.WithMessage(i18n.T("Společný účet domácnosti spravuje jen vlastník."))
		}
		return server, nil, nil
	}
	if err := s.mayUseServer(ctx, actor, server.ID); err != nil {
		return nil, nil, err
	}
	return server, &actor.Principal.ID, nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// store replaces the account with a new row.
func (s *Service) store(ctx context.Context, server *serverRow, principal *string, v secret, expires *time.Time) error {
	id := newID()
	sealed, err := s.seal(v, "account", id, server.ID, deref(principal))
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		// The row lock orders two sign-ins of the same account.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM mcp_servers WHERE id=$1 FOR UPDATE`, server.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM mcp_accounts WHERE server_id=$1 AND principal_id IS NOT DISTINCT FROM $2`,
			server.ID, principal); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO mcp_accounts(id,server_id,principal_id,auth_kind,sealed,expires_at)
			VALUES($1,$2,$3,$4,$5,$6)`, id, server.ID, principal, server.Auth, sealed, expires)
		return err
	})
}

// SetSecret connects an account with a token or a header value.
func (s *Service) SetSecret(ctx context.Context, actor *domain.Identity, serverID, value string) error {
	server, principal, err := s.mayConnect(ctx, actor, serverID)
	if err != nil {
		return err
	}
	value = strings.TrimSpace(value)
	if server.Auth != gwapi.AuthBearer && server.Auth != gwapi.AuthHeader {
		return domain.ErrInvalid.WithMessage(i18n.T("Tento server se nepřipojuje klíčem."))
	}
	if value == "" || len(value) > 16<<10 || strings.ContainsAny(value, "\r\n\x00") {
		return domain.ErrInvalid.WithMessage(i18n.T("Zadejte platný klíč."))
	}
	err = s.store(ctx, server, principal, secret{Value: value}, nil)
	s.audit(ctx, actor, "mcp.account.connect", "mcp_server", serverID, err)
	return err
}

// Disconnect removes the account. Its tokens are revoked by the next Sweep.
func (s *Service) Disconnect(ctx context.Context, actor *domain.Identity, serverID string) error {
	server, principal, err := s.mayConnect(ctx, actor, serverID)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM mcp_accounts WHERE server_id=$1 AND principal_id IS NOT DISTINCT FROM $2`,
		server.ID, principal)
	if err == nil && tag.RowsAffected() == 0 {
		return domain.ErrNotFound
	}
	s.audit(ctx, actor, "mcp.account.disconnect", "mcp_server", serverID, err)
	return err
}

// MyAccounts lists the servers the member can use and the state of his account,
// or of the household's, there.
func (s *Service) MyAccounts(ctx context.Context, actor *domain.Identity) ([]Account, error) {
	if err := person(actor); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT s.id::text, s.name, s.auth_kind, s.account_mode='household',
		s.account_mode='member' OR $2, coalesce(a.status,'')
		FROM mcp_servers s LEFT JOIN mcp_accounts a ON a.server_id=s.id
			AND a.principal_id IS NOT DISTINCT FROM CASE WHEN s.account_mode='member' THEN $1::uuid END
		WHERE s.auth_kind<>'none' AND s.kind<>'app' AND ($2 OR EXISTS(SELECT 1 FROM mcp_grants g JOIN mcp_tools t ON t.id=g.tool_id
			WHERE g.principal_id=$1 AND t.server_id=s.id))
		ORDER BY s.name`, actor.Principal.ID, actor.Principal.IsOwner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a Account, err error) {
		err = r.Scan(&a.ServerID, &a.Server, &a.Auth, &a.Household, &a.CanManage, &a.Status)
		a.Connected = a.Status == "connected"
		return a, err
	})
}

// ConnectionServer says whether one AI connection of the member gets a server.
type ConnectionServer struct {
	ServerID, Server string
	Offered          bool
}

func (s *Service) ownConnection(ctx context.Context, actor *domain.Identity, connectionID string) error {
	if err := person(actor); err != nil {
		return err
	}
	if err := uuid(connectionID); err != nil {
		return err
	}
	var one int
	return notFound(s.pool.QueryRow(ctx, `SELECT 1 FROM connections WHERE id=$1 AND principal_id=$2 AND revoked_at IS NULL`,
		connectionID, actor.Principal.ID).Scan(&one))
}

// ConnectionServers lists the servers a connection of the actor may offer.
func (s *Service) ConnectionServers(ctx context.Context, actor *domain.Identity, connectionID string) ([]ConnectionServer, error) {
	if err := s.ownConnection(ctx, actor, connectionID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT s.id::text, s.name,
		NOT EXISTS(SELECT 1 FROM mcp_connection_servers c WHERE c.connection_id=$2 AND c.server_id=s.id)
		FROM mcp_servers s WHERE EXISTS(SELECT 1 FROM mcp_grants g JOIN mcp_tools t ON t.id=g.tool_id
			WHERE g.principal_id=$1 AND t.server_id=s.id) ORDER BY s.name`, actor.Principal.ID, connectionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c ConnectionServer, err error) {
		err = r.Scan(&c.ServerID, &c.Server, &c.Offered)
		return c, err
	})
}

// SetOffered hides a server from one of the actor's connections, or shows it
// again. It never gives a right the member does not have.
func (s *Service) SetOffered(ctx context.Context, actor *domain.Identity, connectionID, serverID string, offered bool) error {
	if err := s.ownConnection(ctx, actor, connectionID); err != nil {
		return err
	}
	if _, err := s.server(ctx, serverID); err != nil {
		return err
	}
	q := `INSERT INTO mcp_connection_servers(connection_id,server_id) VALUES($1,$2) ON CONFLICT DO NOTHING`
	if offered {
		q = `DELETE FROM mcp_connection_servers WHERE connection_id=$1 AND server_id=$2`
	}
	_, err := s.pool.Exec(ctx, q, connectionID, serverID)
	s.audit(ctx, actor, "mcp.connection.servers", "connection", connectionID, err)
	return err
}

const (
	refreshMargin = time.Minute      // renew a token this long before it ends
	refreshLimit  = 45 * time.Second // of one renewal, below the lease
)

// credential returns what to send for a member and the account it comes from.
func (s *Service) credential(ctx context.Context, server *serverRow, principalID string) (gwapi.Auth, *string, error) {
	auth := gwapi.Auth{Kind: server.Auth, Header: server.Header}
	if server.Auth == gwapi.AuthNone {
		return auth, nil, nil
	}
	var principal *string
	if server.AccountMode == "member" {
		principal = &principalID
	}
	wait := time.Now().Add(20 * time.Second)
	// A token just renewed is used even if it lives shorter than the margin.
	renewed := false
	for {
		var id, status string
		var sealed []byte
		var stale bool
		err := s.pool.QueryRow(ctx, `SELECT id::text, status, sealed, coalesce(expires_at <= now()+make_interval(secs => $3), false)
			FROM mcp_accounts WHERE server_id=$1 AND principal_id IS NOT DISTINCT FROM $2 AND auth_kind=$4`,
			server.ID, principal, refreshMargin.Seconds(), server.Auth).Scan(&id, &status, &sealed, &stale)
		if errors.Is(err, pgx.ErrNoRows) {
			return auth, nil, ErrAccountMissing
		}
		if err != nil {
			return auth, nil, err
		}
		if status != "connected" {
			return auth, nil, ErrNeedsReconnect
		}
		v, err := s.open(sealed, "account", id, server.ID, deref(principal))
		if err != nil {
			// Sealed with another key: only signing in again helps.
			slog.WarnContext(ctx, "stored credential cannot be opened", "server_id", server.ID, "err", err)
			_, err = s.pool.Exec(ctx, `UPDATE mcp_accounts SET status='needs_reconnect' WHERE id=$1`, id)
			return auth, nil, errors.Join(ErrNeedsReconnect, err)
		}
		switch {
		case server.Auth == gwapi.AuthBearer:
			auth.Token = v.Value
		case server.Auth == gwapi.AuthHeader:
			auth.Value = v.Value
		case !stale || renewed:
			auth.Token = v.Access
		default:
			done, err := s.refresh(ctx, server, id, principal)
			if err != nil {
				return auth, nil, err
			}
			renewed = done
			if !done {
				// Somebody else is renewing it.
				if time.Now().After(wait) || ctx.Err() != nil {
					return auth, nil, ErrBusy
				}
				time.Sleep(50 * time.Millisecond)
			}
			continue
		}
		return auth, &id, nil
	}
}

// refresh renews the tokens of one account. A lease in the database makes it one
// at a time across processes; false means another holds it. The new tokens are
// written in one statement and only by the holder, so a crash leaves either the
// old or the new ones. If the server had already replaced the old refresh token,
// the next attempt gets invalid_grant once and asks for a new sign-in.
func (s *Service) refresh(ctx context.Context, server *serverRow, accountID string, principal *string) (bool, error) {
	// A client that goes away must not lose tokens the server already rotated.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshLimit)
	defer cancel()
	lease := newID()
	var sealed []byte
	err := s.pool.QueryRow(ctx, `UPDATE mcp_accounts SET refresh_lease=$2, refresh_until=now()+interval '1 minute'
		WHERE id=$1 AND (refresh_until IS NULL OR refresh_until<now()) AND expires_at <= now()+make_interval(secs => $3)
		RETURNING sealed`, accountID, lease, refreshMargin.Seconds()).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	finish := func(q string, args ...any) error {
		_, err := s.pool.Exec(ctx, q, append([]any{accountID, lease}, args...)...)
		return err
	}
	release := `UPDATE mcp_accounts SET refresh_lease=NULL, refresh_until=NULL WHERE id=$1 AND refresh_lease=$2`
	dead := `UPDATE mcp_accounts SET status='needs_reconnect', refresh_lease=NULL, refresh_until=NULL WHERE id=$1 AND refresh_lease=$2`
	v, err := s.open(sealed, "account", accountID, server.ID, deref(principal))
	if err != nil {
		return false, errors.Join(ErrNeedsReconnect, err, finish(dead))
	}
	if v.Refresh == "" || v.Client == nil {
		return false, errors.Join(ErrNeedsReconnect, finish(dead))
	}
	token, err := s.gw.Refresh(ctx, gwapi.RefreshRequest{Target: s.target(ctx, server), RefreshRequest: oauth.RefreshRequest{
		Issuer: v.Issuer, Client: *v.Client, RefreshToken: v.Refresh, Resource: v.Resource}})
	if err != nil {
		public := gatewayError(err)
		q := release
		if errors.Is(public, ErrNeedsReconnect) {
			q = dead
		}
		return false, errors.Join(public, finish(q))
	}
	v.Access = token.AccessToken
	if token.RefreshToken != "" {
		v.Refresh = token.RefreshToken
	}
	next, err := s.seal(v, "account", accountID, server.ID, deref(principal))
	if err != nil {
		return false, errors.Join(err, finish(release))
	}
	return true, finish(`UPDATE mcp_accounts SET sealed=$3, expires_at=$4, refresh_lease=NULL, refresh_until=NULL
		WHERE id=$1 AND refresh_lease=$2`, next, expiry(token.ExpiresIn))
}

// expiry is nil when the server did not say.
func expiry(seconds int64) *time.Time {
	if seconds <= 0 {
		return nil
	}
	t := time.Now().Add(time.Duration(min(seconds, 366*24*3600)) * time.Second)
	return &t
}
