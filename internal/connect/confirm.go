package connect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"

	"github.com/jackc/pgx/v5"
)

const (
	confirmationLife = 15 * time.Minute
	// freshSession: confirming needs a sign-in this recent.
	freshSession = 15 * time.Minute
	maxResult    = 64 << 10
	// What a person can still read before saying yes.
	maxOrderArguments = 32 << 10
	maxWaiting        = 20 // confirmations of one member
	repeatWindow      = "24 hours"
)

// went selects the orders of the same content that may have reached the server:
// $1 member, $2 tool, $3 sameHash of the arguments, $4 the confirmation itself.
const went = ` FROM mcp_confirmations e WHERE e.principal_id=$1 AND e.tool=$2 AND e.same_hash=$3 AND e.id<>$4
	AND e.state IN ('executing','done','unknown') AND coalesce(e.decided_at,e.created_at)>now()-interval '` + repeatWindow + `'`

// request creates the confirmation of an order, or returns the one already
// waiting for exactly this content. A changed content cancels the older one.
func (s *Service) request(ctx context.Context, id *domain.Identity, tool *usable, args []byte) (*Waiting, error) {
	if len(args) > maxOrderArguments {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Objednávka je na potvrzení příliš velká: parametry smí mít nejvýše 32 KiB, aby je člověk přečetl."))
	}
	_, account, err := s.credential(ctx, &tool.serverRow, id.Principal.ID)
	if err != nil {
		return nil, err
	}
	base, err := s.base(ctx)
	if err != nil {
		return nil, err
	}
	hash := hashArguments(args)
	out := &Waiting{}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One request of a member at a time, for the limit and the one waiting
		// confirmation of a tool.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, id.Principal.ID); err != nil {
			return err
		}
		if err := holdPermissions(ctx, tx); err != nil {
			return err
		}
		if !s.on(ctx) {
			return errOff
		}
		now, err := permitted(ctx, tx, id.Principal.ID, id.ConnectionID, tool.toolID)
		if err != nil {
			return err
		}
		if now == nil || now.class != ClassOrder || now.fingerprint != tool.fingerprint {
			return errNoTool
		}
		err = tx.QueryRow(ctx, `SELECT id::text, expires_at FROM mcp_confirmations WHERE principal_id=$1 AND tool_id=$2
			AND state='waiting' AND expires_at>now() AND args_hash=$3 AND fingerprint=$4 AND account_id IS NOT DISTINCT FROM $5
			AND connection_id IS NOT DISTINCT FROM nullif($6,'')::uuid`,
			id.Principal.ID, tool.toolID, hash, tool.fingerprint, account, id.ConnectionID).Scan(&out.ID, &out.Expires)
		if err != pgx.ErrNoRows {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_confirmations SET state='canceled' WHERE principal_id=$1 AND tool_id=$2
			AND state='waiting'`, id.Principal.ID, tool.toolID); err != nil {
			return err
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM mcp_confirmations WHERE principal_id=$1 AND state='waiting'
			AND expires_at>now()`, id.Principal.ID).Scan(&waiting); err != nil {
			return err
		}
		if waiting >= maxWaiting {
			return domain.ErrStateConflict.WithMessage(fmt.Sprintf(i18n.T("Na potvrzení už čeká %d objednávek, další nejde přidat. ")+
				i18n.T("Nejdřív některé potvrďte nebo zamítněte: %s%s"), maxWaiting, base, ConfirmationPath))
		}
		return tx.QueryRow(ctx, `INSERT INTO mcp_confirmations(principal_id,connection_id,tool_id,account_id,tool,server_name,
			arguments,args_hash,fingerprint,expires_at,same_hash)
			VALUES($1,nullif($2,'')::uuid,$3,$4,$5,$6,$7,$8,$9,now()+make_interval(secs => $10),$11)
			RETURNING id::text, expires_at`, id.Principal.ID, id.ConnectionID, tool.toolID, account, tool.exposed, tool.Name,
			string(args), hash, tool.fingerprint, confirmationLife.Seconds(), sameHash(args)).Scan(&out.ID, &out.Expires)
	})
	out.URL = base + ConfirmationPath + out.ID
	return out, err
}

// Confirmation is what a person decides about. Arguments are exactly what would
// be sent; hand Hash back to Confirm.
type Confirmation struct {
	ID, Tool, Server, Member string
	Arguments, Hash          string
	State                    string // waiting executing done failed rejected canceled expired unknown
	Created, Expires         time.Time
	Result, ErrorCode        string // Result is untrusted text of the server
	CanDecide                bool
	// Earlier is the same order that may already have gone through, for a
	// waiting one only: confirming it then needs a second yes.
	Earlier *Earlier

	principalID, connectionID, toolID, fingerprint, sameHash string
	accountID                                                *string
}

// Earlier is what happened to an order of the same content.
type Earlier struct {
	At            time.Time
	State, Result string // Result is untrusted text of the server
}

// A member decides about his own orders; those of a child the owner does.
const confirmationQuery = `SELECT c.id::text, c.tool, c.server_name, p.display_name, c.arguments, c.args_hash,
	CASE WHEN c.state='waiting' AND c.expires_at<=now() THEN 'expired' ELSE c.state END,
	c.created_at, c.expires_at, c.result, c.error_code,
	CASE WHEN p.profile='child' THEN $2 ELSE c.principal_id=$1 END,
	c.principal_id::text, coalesce(c.connection_id::text,''), coalesce(c.tool_id::text,''), c.fingerprint, c.account_id::text, c.same_hash
	FROM mcp_confirmations c JOIN principals p ON p.id=c.principal_id
	WHERE (c.principal_id=$1 OR $2 AND p.profile='child')`

func scanConfirmation(r pgx.CollectableRow) (c Confirmation, err error) {
	err = r.Scan(&c.ID, &c.Tool, &c.Server, &c.Member, &c.Arguments, &c.Hash, &c.State, &c.Created, &c.Expires,
		&c.Result, &c.ErrorCode, &c.CanDecide, &c.principalID, &c.connectionID, &c.toolID, &c.fingerprint, &c.accountID, &c.sameHash)
	c.CanDecide = c.CanDecide && c.State == "waiting"
	return c, err
}

// Confirmations lists the actor's orders, and for the owner those of children.
func (s *Service) Confirmations(ctx context.Context, actor *domain.Identity) ([]Confirmation, error) {
	if err := person(actor); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, confirmationQuery+` ORDER BY (c.state='waiting') DESC,
		-- what may have gone through comes before what did not
		(c.state IN ('executing','done','failed','unknown')) DESC, c.created_at DESC LIMIT 100`,
		actor.Principal.ID, actor.Principal.IsOwner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanConfirmation)
}

// Confirmation returns one of them.
func (s *Service) Confirmation(ctx context.Context, actor *domain.Identity, id string) (*Confirmation, error) {
	if err := person(actor); err != nil {
		return nil, err
	}
	if err := uuid(id); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, confirmationQuery+` AND c.id=$3`, actor.Principal.ID, actor.Principal.IsOwner, id)
	if err != nil {
		return nil, err
	}
	c, err := pgx.CollectExactlyOneRow(rows, scanConfirmation)
	if err != nil {
		return &c, notFound(err)
	}
	if c.State == "waiting" {
		var e Earlier
		err = s.pool.QueryRow(ctx, `SELECT coalesce(e.decided_at,e.created_at), e.state, e.result`+went+` ORDER BY 1 DESC LIMIT 1`,
			c.principalID, c.Tool, c.sameHash, c.ID).Scan(&e.At, &e.State, &e.Result)
		switch {
		case err == nil:
			c.Earlier = &e
		case errors.Is(err, pgx.ErrNoRows):
			err = nil
		}
	}
	return &c, err
}

// Undecided counts the orders the actor should decide now.
func (s *Service) Undecided(ctx context.Context, actor *domain.Identity) (n int, err error) {
	if err := person(actor); err != nil {
		return 0, err
	}
	err = s.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_confirmations c JOIN principals p ON p.id=c.principal_id
		WHERE c.state='waiting' AND c.expires_at>now()
		AND CASE WHEN p.profile='child' THEN $2 ELSE c.principal_id=$1 END`,
		actor.Principal.ID, actor.Principal.IsOwner).Scan(&n)
	return n, err
}

// fresh is the proof of a person: a web session signed in recently.
// Fresh tells whether the actor signed in recently enough to confirm an order:
// ErrReauth when not.
func (s *Service) Fresh(ctx context.Context, actor *domain.Identity) error {
	var ok bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM connections WHERE id=$1 AND principal_id=$2 AND kind='session'
		AND scope<>$4 AND revoked_at IS NULL AND created_at > now()-make_interval(secs => $3))`,
		actor.ConnectionID, actor.Principal.ID, freshSession.Seconds(), identity.StaleSignIn).Scan(&ok)
	if err == nil && !ok {
		err = ErrReauth
	}
	return err
}

// ErrRepeat asks for the second yes of an order that may already have gone.
var ErrRepeat = &domain.Error{Code: "order_repeated", Status: http.StatusConflict,
	Message: i18n.T("Stejná objednávka už mohla proběhnout. Chcete-li ji odeslat znovu, zaškrtněte to. Zatím se nic neodeslalo.")}

var errNoLonger = domain.ErrApprovalInvalid.WithMessage(i18n.T("Toto potvrzení už neplatí. Nic se neodeslalo."))

// Confirm executes the order the person has seen: exactly one attempt. An
// outcome that cannot be known is "unknown" and is never repeated. again is the
// second yes for an order with an Earlier one.
func (s *Service) Confirm(ctx context.Context, actor *domain.Identity, id, hash string, again bool) (*Confirmation, error) {
	c, err := s.Confirmation(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if c.State == "waiting" && !c.CanDecide {
		return nil, domain.ErrForbidden.WithMessage(i18n.T("Tuto objednávku potvrzuje vlastník."))
	}
	// Before stillAllowed, which would cancel the order for good.
	if !s.on(ctx) {
		return nil, errOff
	}
	if err := s.Fresh(ctx, actor); err != nil {
		return nil, err
	}
	if c.State != "waiting" || hash != c.Hash || hashArguments([]byte(c.Arguments)) != c.Hash {
		return nil, errNoLonger
	}
	if c.Earlier != nil && !again {
		return nil, ErrRepeat
	}
	// The requester must still have the right, through the same connection and
	// foreign account, to the same definition of the tool.
	tool, err := s.stillAllowed(ctx, s.pool, c)
	if errors.Is(err, errNoLonger) {
		return nil, s.cancel(ctx, c)
	}
	if err != nil {
		return nil, err
	}
	release, err := s.enter(ctx, tool.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	auth, account, err := s.credential(ctx, &tool.serverRow, c.principalID)
	if err != nil {
		return nil, err
	}
	if deref(account) != deref(c.accountID) {
		return nil, s.cancel(ctx, c)
	}
	// The right is read again, after the token, and written down together with
	// the start: a withdrawal either comes first or waits. Written before
	// anything is sent: from here a crash means "unknown".
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) (err error) {
		if err := holdPermissions(ctx, tx); err != nil {
			return err
		}
		// The owner may have switched the part off while the token was renewed.
		if !s.on(ctx) {
			return errOff
		}
		since, err := s.switchedOn(ctx, tx)
		if err != nil {
			return err
		}
		// Read a second time: switched off or unreadable meanwhile.
		if s.cfg.Since != nil && since.IsZero() {
			return errOff
		}
		if c.Created.Before(since) {
			return errNoLonger
		}
		if tool, err = s.stillAllowed(ctx, tx, c); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE mcp_confirmations SET state='executing', decided_by=$2, decided_at=now()
			WHERE id=$1 AND state='waiting' AND expires_at>now() AND args_hash=$3`, c.ID, actor.Principal.ID, hash)
		if err == nil && tag.RowsAffected() != 1 {
			err = errNoLonger
		}
		return err
	})
	if errors.Is(err, errNoLonger) {
		return nil, s.cancel(ctx, c)
	}
	if err != nil {
		return nil, err
	}
	// The person closing the page must not leave the outcome unrecorded.
	sendCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), (gwapi.MaxTimeout+30)*time.Second)
	defer stop()
	res, err := s.send(sendCtx, tool, c.principalID, auth, account, []byte(c.Arguments))
	state, result, code := outcome(res, err)
	s.audit(ctx, actor, "mcp.order.confirm", "mcp_tool", tool.exposed, resultError(res, err))
	// Its own limit: the send may have used up the other one.
	after, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if _, err := s.pool.Exec(after, `UPDATE mcp_confirmations SET state=$2, result=$3, error_code=$4
		WHERE id=$1 AND state='executing'`, c.ID, state, result, code); err != nil {
		return nil, err
	}
	return s.Confirmation(after, actor, id)
}

// switchedOn is Config.Since in the time of the database, whose clock dates the
// orders: the difference is taken so that it errs towards a later switching on.
func (s *Service) switchedOn(ctx context.Context, db querier) (time.Time, error) {
	if s.cfg.Since == nil {
		return time.Time{}, nil
	}
	here := time.Now()
	since := s.cfg.Since(ctx)
	if since.IsZero() {
		return since, nil
	}
	var there time.Time
	if err := db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&there); err != nil {
		return time.Time{}, err
	}
	return since.Add(there.Sub(here)), nil
}

// stillAllowed is the tool of a confirmation if the requester may still have it
// run: through the same open connection, as an order, in the same definition.
func (s *Service) stillAllowed(ctx context.Context, db querier, c *Confirmation) (*usable, error) {
	if c.connectionID == "" || c.toolID == "" {
		return nil, errNoLonger
	}
	now, err := permitted(ctx, db, c.principalID, c.connectionID, c.toolID)
	if err == nil && (now == nil || now.class != ClassOrder || now.fingerprint != c.fingerprint) {
		err = errNoLonger
	}
	return now, err
}

// cancel ends a confirmation that lost its ground.
func (s *Service) cancel(ctx context.Context, c *Confirmation) error {
	if _, err := s.pool.Exec(ctx, `UPDATE mcp_confirmations SET state='canceled' WHERE id=$1 AND state='waiting'`, c.ID); err != nil {
		return err
	}
	return errNoLonger
}

// outcome maps the one attempt to the final state.
func outcome(res *gwapi.CallResponse, err error) (state, result, code string) {
	if err != nil {
		code = codeOf(err)
		var g *gwapi.Error
		if !errors.As(err, &g) || g.Outcome == gwapi.OutcomeUnknown {
			return "unknown", "", code
		}
		return "failed", "", code
	}
	var b strings.Builder
	for _, part := range res.Content {
		b.WriteString(part.Text)
		b.WriteByte('\n')
	}
	b.Write(res.Structured)
	result = strings.ToValidUTF8(b.String()[:min(b.Len(), maxResult)], "")
	if res.IsError {
		return "failed", result, errToolFailed.Code
	}
	return "done", result, ""
}

// Reject refuses a waiting order.
func (s *Service) Reject(ctx context.Context, actor *domain.Identity, id string) error {
	c, err := s.Confirmation(ctx, actor, id)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE mcp_confirmations SET state='rejected', decided_by=$2, decided_at=now()
		WHERE id=$1 AND state='waiting'`, c.ID, actor.Principal.ID)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNoLonger
	}
	s.audit(ctx, actor, "mcp.order.reject", "mcp_tool", c.Tool, err)
	return err
}

const (
	maxRevocations = 10 // per sweep
	revokeAttempts = 5
)

// CancelWaiting ends every waiting order: the owner is switching the servers
// off, or on again, and none of them may come back.
func (s *Service) CancelWaiting(ctx context.Context, actor *domain.Identity) error {
	if err := owner(actor); err != nil {
		return err
	}
	return s.cancelWaiting(ctx)
}

func (s *Service) cancelWaiting(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Waits for a confirmation being made or started, as a withdrawal does.
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE mcp_confirmations SET state='canceled' WHERE state='waiting'`)
		return err
	})
}

// Sweep expires confirmations, declares interrupted ones unknown, revokes the
// tokens of removed accounts and forgets old records. Run it periodically.
func (s *Service) Sweep(ctx context.Context) error {
	// The part may have been switched off elsewhere than on the web.
	if !s.on(ctx) {
		if err := s.cancelWaiting(ctx); err != nil {
			return err
		}
	}
	since, err := s.switchedOn(ctx, s.pool)
	if err != nil {
		return err
	}
	if !since.IsZero() {
		if _, err := s.pool.Exec(ctx, `UPDATE mcp_confirmations SET state='canceled'
			WHERE state='waiting' AND created_at<$1`, since); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE mcp_confirmations SET state='expired' WHERE state='waiting' AND expires_at<=now()`,
		// Longer than any attempt takes: the process that sent it is gone.
		`UPDATE mcp_confirmations SET state='unknown' WHERE state='executing' AND decided_at<now()-interval '5 minutes'`,
		`DELETE FROM mcp_confirmations WHERE state NOT IN ('waiting','executing') AND created_at<now()-interval '30 days'`,
		`DELETE FROM mcp_oauth_states WHERE expires_at<now()`,
		// A token that could not be revoked was told for a month.
		`DELETE FROM mcp_revocations WHERE failed AND created_at<now()-interval '30 days'`,
	} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			return err
		}
	}
	return errors.Join(s.sweepApps(ctx), s.revoke(ctx))
}

// Unrevoked is an access the Hub could not revoke at the service.
type Unrevoked struct {
	Server, Member string // Member is empty for the household's account
}

// Unrevoked lists those of the actor's accounts, and for the owner all.
func (s *Service) Unrevoked(ctx context.Context, actor *domain.Identity) ([]Unrevoked, error) {
	if err := person(actor); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT r.server_name, coalesce(p.display_name,'')
		FROM mcp_revocations r LEFT JOIN principals p ON p.id=r.principal_id
		WHERE r.failed AND (r.principal_id=$1 OR $2) ORDER BY 1,2`, actor.Principal.ID, actor.Principal.IsOwner)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Unrevoked])
}

type revocation struct {
	account, server, principal, url, kind string
	allowPrivate                          bool
	sealed                                []byte
}

func (s *Service) revoke(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `UPDATE mcp_revocations SET attempts=attempts+1 WHERE account_id IN
		(SELECT account_id FROM mcp_revocations WHERE NOT failed ORDER BY attempts, created_at LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING account_id::text, server_id::text, coalesce(principal_id::text,''), url, kind, allow_private, sealed`, maxRevocations)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (v revocation, err error) {
		err = r.Scan(&v.account, &v.server, &v.principal, &v.url, &v.kind, &v.allowPrivate, &v.sealed)
		return v, err
	})
	if err != nil {
		return err
	}
	for _, r := range list {
		if !s.revokeOne(ctx, r) {
			slog.WarnContext(ctx, "token revocation failed", "server_id", r.server)
			if _, err := s.pool.Exec(ctx, `UPDATE mcp_revocations SET failed=true, sealed='' WHERE account_id=$1 AND attempts>=$2`, r.account, revokeAttempts); err != nil {
				return err
			}
			continue
		}
		if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_revocations WHERE account_id=$1`, r.account); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) revokeOne(ctx context.Context, r revocation) bool {
	v, err := s.open(r.sealed, "account", r.account, r.server, r.principal)
	if err != nil || v.Client == nil {
		return false
	}
	token, hint := v.Refresh, "refresh_token"
	if token == "" {
		token, hint = v.Access, "access_token"
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_, err = s.gw.Revoke(ctx, gwapi.RevokeRequest{
		Target:        gwapi.Target{ServerID: r.server, Kind: r.kind, URL: r.url, AllowPrivate: r.allowPrivate},
		RevokeRequest: oauth.RevokeRequest{Issuer: v.Issuer, Client: *v.Client, Token: token, Hint: hint},
	})
	return err == nil
}
