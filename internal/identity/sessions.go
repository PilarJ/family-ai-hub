package identity

import (
	"context"
	"errors"
	"fmt"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const (
	SessionTTL = 12 * time.Hour

	lockAfter  = 5 // failed attempts before the account is paused, doubling from 1 min
	maxBackoff = 15 * time.Minute
	maxUnknown = 1000
)

func backoff(failed int) time.Duration {
	if failed < lockAfter {
		return 0
	}
	return min(time.Minute<<min(failed-lockAfter, 10), maxBackoff)
}

// newSession creates a session connection with a fresh token.
func newSession(ctx context.Context, tx pgx.Tx, principalID string, aud domain.Audience) (string, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM connections c WHERE principal_id=$1 AND kind='session'
		AND NOT EXISTS(SELECT 1 FROM tokens t WHERE t.connection_id=c.id AND t.expires_at>now())`, principalID); err != nil {
		return "", err
	}
	token := NewToken("hubs_")
	var connID string
	if err := tx.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_name,audience)
		VALUES($1,'session',$3,$2) RETURNING id::text`, principalID, string(aud), i18n.T("Webový prohlížeč")).Scan(&connID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind,expires_at)
		VALUES($1,$2,'access',now()+make_interval(secs => $3))`, HashToken(token), connID, SessionTTL.Seconds()); err != nil {
		return "", err
	}
	id := &domain.Identity{Principal: domain.Principal{ID: principalID}, ConnectionID: connID}
	return token, audit.Write(ctx, tx, id, "session.login", "connection", connID, "ok")
}

// lockColumns names the counter and pause of a listener. They are separate so
// that guesses from the internet never lock anybody out at home.
func lockColumns(aud domain.Audience) (count, until string) {
	if aud == domain.AudiencePublic {
		return "public_failed_count", "public_locked_until"
	}
	return "failed_count", "locked_until"
}

// unknownAttempt mirrors the account lockout for names that cannot log in.
func (s *Service) unknownAttempt(name string, aud domain.Audience) error {
	name = string(aud) + "/" + name
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.unknown[name]
	if f == nil {
		if len(s.unknown) >= maxUnknown {
			clear(s.unknown)
		}
		f = &failures{}
		s.unknown[name] = f
	}
	if time.Now().Before(f.until) {
		return domain.ErrRateLimited
	}
	f.count++
	f.until = time.Now().Add(backoff(f.count))
	return nil
}

// VerifyPassword asks a logged in person for the password once more, before a
// step that a forgotten open browser must not be enough for. Wrong attempts
// count towards the same lockout as a login.
func (s *Service) VerifyPassword(ctx context.Context, id *domain.Identity, password string, aud domain.Audience) error {
	principalID, stored, err := s.checkPassword(ctx, id.Principal.Name, password, aud)
	if err != nil {
		return err
	}
	if principalID != id.Principal.ID {
		return domain.ErrUnauthorized.WithMessage(i18n.T("Nesprávné heslo."))
	}
	count, until := lockColumns(aud)
	_, err = s.pool.Exec(ctx, `UPDATE local_credentials SET `+count+`=0, `+until+`=NULL
		WHERE principal_id=$1 AND password_hash=$2`, principalID, stored)
	return err
}

// ChangePassword replaces the password of a logged in person who knows the old
// one; wrong attempts count like wrong logins. Other browsers are signed out,
// connected apps and tokens stay.
func (s *Service) ChangePassword(ctx context.Context, id *domain.Identity, old, next string, aud domain.Audience) error {
	if err := checkNewPassword(next); err != nil {
		return err
	}
	principalID, stored, err := s.checkPassword(ctx, id.Principal.Name, old, aud)
	if err != nil {
		return err
	}
	wrong := domain.ErrUnauthorized.WithMessage(i18n.T("Nesprávné heslo."))
	if principalID != id.Principal.ID {
		return wrong
	}
	hash, err := hashPassword(ctx, next)
	if err != nil {
		return err
	}
	return s.locked(ctx, id, func(tx pgx.Tx) error {
		// A recovery running meanwhile wins.
		tag, err := tx.Exec(ctx, `UPDATE local_credentials SET password_hash=$3, failed_count=0, locked_until=NULL,
			public_failed_count=0, public_locked_until=NULL, updated_at=now()
			WHERE principal_id=$1 AND password_hash=$2`, principalID, stored, hash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return wrong
		}
		if _, err := tx.Exec(ctx, `UPDATE connections SET revoked_at=now()
			WHERE principal_id=$1 AND kind='session' AND id<>$2 AND revoked_at IS NULL`, principalID, id.ConnectionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE invites SET used_at=now() WHERE principal_id=$1 AND used_at IS NULL`, principalID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "account.password", "principal", principalID, "ok")
	})
}

// RecentSignIn is how long after signing in a session counts as confirmed: for
// sensitive changes of an account without a password, and for the OAuth consent
// of any account.
const RecentSignIn = 5 * time.Minute

// ExternalSignIn tells whether the account has no password (it signs in through
// the external provider only) and whether this session was signed in a moment
// ago. The time is that of the sign-in, not of the last request.
func (s *Service) ExternalSignIn(ctx context.Context, id *domain.Identity) (external, recent bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM local_credentials WHERE principal_id=$1),
		EXISTS(SELECT 1 FROM connections WHERE id=$2 AND principal_id=$1 AND kind='session' AND scope<>$3
			AND revoked_at IS NULL AND created_at>now()-make_interval(secs => $4))`,
		id.Principal.ID, id.ConnectionID, StaleSignIn, RecentSignIn.Seconds()).Scan(&external, &recent)
	return external, recent, err
}

// StaleSignIn marks, in the scope of a session, one the external provider did
// not vouch for as a sign-in just now. Nothing that asks for a recent sign-in may
// count it.
const StaleSignIn = "stale-sign-in"

// MarkStaleSignIn keeps the session from counting as a recent sign-in when the
// provider says the person entered nothing just now.
func (s *Service) MarkStaleSignIn(ctx context.Context, sessionToken string) error {
	_, err := s.pool.Exec(ctx, `UPDATE connections c SET scope=$2 FROM tokens t
		WHERE t.connection_id=c.id AND t.token_hash=$1 AND c.kind='session'`, HashToken(sessionToken), StaleSignIn)
	return err
}

// checkPassword counts the attempt and verifies the password; it returns the
// account and the hash that matched.
func (s *Service) checkPassword(ctx context.Context, name, password string, aud domain.Audience) (string, string, error) {
	// The attempt is counted before the password is checked, so parallel
	// guesses cannot slip past the lockout.
	var principalID, stored string
	count, until := lockColumns(aud)
	err := s.pool.QueryRow(ctx, fmt.Sprintf(`UPDATE local_credentials c SET %[1]s=c.%[1]s+1,
		%[2]s=CASE WHEN c.%[1]s+1>=$2
			THEN now()+make_interval(mins => least(power(2, least(c.%[1]s+1-$2, 10)), $3)::int) END
		FROM principals p WHERE p.id=c.principal_id AND p.name=$1 AND p.status='active'
		AND (c.%[2]s IS NULL OR c.%[2]s<=now())
		RETURNING p.id::text, c.password_hash`, count, until), name, lockAfter, maxBackoff.Minutes()).Scan(&principalID, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		var locked bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_credentials c JOIN principals p ON p.id=c.principal_id
			WHERE p.name=$1 AND p.status='active' AND c.`+until+`>now())`, name).Scan(&locked); err != nil {
			return "", "", err
		}
		if locked {
			return "", "", domain.ErrRateLimited
		}
		if err := s.unknownAttempt(name, aud); err != nil {
			return "", "", err
		}
		if _, err := verifyPassword(ctx, "", password); err != nil {
			return "", "", err
		}
		return "", "", domain.ErrUnauthorized.WithMessage(i18n.T("Nesprávné jméno nebo heslo."))
	}
	if err != nil {
		return "", "", err
	}
	ok, err := verifyPassword(ctx, stored, password)
	if err != nil {
		return "", "", err
	}
	if !ok {
		who := &domain.Identity{Principal: domain.Principal{ID: principalID}}
		audit.Denied(ctx, s.pool, who, "session.login", "principal", principalID, domain.ErrUnauthorized)
		return "", "", domain.ErrUnauthorized.WithMessage(i18n.T("Nesprávné jméno nebo heslo."))
	}
	return principalID, stored, nil
}

// Login verifies a local password.
func (s *Service) Login(ctx context.Context, name, password string, aud domain.Audience) (string, *domain.Identity, error) {
	if len(name) > 32 {
		name = name[:32]
	}
	principalID, stored, err := s.checkPassword(ctx, name, password, aud)
	if err != nil {
		return "", nil, err
	}
	count, until := lockColumns(aud)
	var token string
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		// A recovery running meanwhile replaces the password; the old one must
		// then not open a new session.
		tag, err := tx.Exec(ctx, `UPDATE local_credentials SET `+count+`=0, `+until+`=NULL
			WHERE principal_id=$1 AND password_hash=$2`, principalID, stored)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrUnauthorized.WithMessage(i18n.T("Nesprávné jméno nebo heslo."))
		}
		token, err = newSession(ctx, tx, principalID, aud)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return s.withIdentity(ctx, token, aud)
}

func (s *Service) withIdentity(ctx context.Context, token string, aud domain.Audience) (string, *domain.Identity, error) {
	id, err := s.Authenticate(ctx, token, aud)
	if err != nil {
		return "", nil, err
	}
	return token, id, nil
}

var errInvite = domain.ErrNotFound.WithMessage(i18n.T("Pozvánka neplatí. Mohla vypršet nebo už byla použita."))

// InviteInfo tells whom a still valid invite is for.
func (s *Service) InviteInfo(ctx context.Context, inviteToken string) (domain.Principal, error) {
	var p domain.Principal
	err := s.pool.QueryRow(ctx, `SELECT p.id::text, p.kind, p.profile, p.name, p.display_name, p.is_owner, p.status
		FROM invites i JOIN principals p ON p.id=i.principal_id
		WHERE i.token_hash=$1 AND i.used_at IS NULL AND i.expires_at>now() AND p.status='active'`, HashToken(inviteToken)).
		Scan(&p.ID, &p.Kind, &p.Profile, &p.Name, &p.DisplayName, &p.IsOwner, &p.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Principal{}, errInvite
	}
	return p, err
}

const enrolledSQL = `(EXISTS(SELECT 1 FROM local_credentials WHERE principal_id=$1)
	OR EXISTS(SELECT 1 FROM identity_links WHERE principal_id=$1))`

// InviteResetsAccess reports whether accepting the invite recovers an account
// that already has a login, which disconnects everything it had.
func (s *Service) InviteResetsAccess(ctx context.Context, inviteToken string) (bool, error) {
	p, err := s.InviteInfo(ctx, inviteToken)
	if err != nil {
		return false, err
	}
	var enrolled bool
	err = s.pool.QueryRow(ctx, "SELECT "+enrolledSQL, p.ID).Scan(&enrolled)
	return enrolled, err
}

// HoldSession keeps the caller's connection from being revoked until the
// transaction ends. Whatever issues a new credential calls it first, so that a
// revocation either sees the credential or prevents it.
func HoldSession(ctx context.Context, tx pgx.Tx, id *domain.Identity) error {
	if id == nil { // the host administrator on the command line
		return nil
	}
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM connections WHERE id=$1 AND revoked_at IS NULL FOR SHARE`, id.ConnectionID).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUnauthorized
	}
	return err
}

// consumeInvite uses up an invite; the row lock lets exactly one caller win.
// For an account that already had a login this is a recovery: nothing that was
// able to get in before keeps working.
func consumeInvite(ctx context.Context, tx pgx.Tx, inviteHash []byte) (principalID string, err error) {
	err = tx.QueryRow(ctx, `UPDATE invites i SET used_at=now() FROM principals p
		WHERE i.token_hash=$1 AND i.used_at IS NULL AND i.expires_at>now() AND p.id=i.principal_id AND p.status='active'
		RETURNING p.id::text`, inviteHash).Scan(&principalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errInvite
	}
	if err != nil {
		return "", err
	}
	var enrolled bool
	if err := tx.QueryRow(ctx, "SELECT "+enrolledSQL, principalID).Scan(&enrolled); err != nil || !enrolled {
		return principalID, err
	}
	// Order matters. Revoking first waits for requests that are just issuing
	// something under an old session (see HoldSession). Removing the logins and
	// codes waits for logins and code exchanges in flight, whose connections the
	// second revocation then sees.
	for _, q := range []string{
		`UPDATE connections SET revoked_at=now() WHERE principal_id=$1 AND revoked_at IS NULL`,
		`UPDATE invites SET used_at=now() WHERE principal_id=$1 AND used_at IS NULL`,
		`DELETE FROM local_credentials WHERE principal_id=$1`,
		`DELETE FROM identity_links WHERE principal_id=$1`,
		`DELETE FROM oauth_codes WHERE principal_id=$1`,
		`UPDATE connections SET revoked_at=now() WHERE principal_id=$1 AND revoked_at IS NULL`,
	} {
		if _, err := tx.Exec(ctx, q, principalID); err != nil {
			return "", err
		}
	}
	return principalID, audit.Write(ctx, tx, &domain.Identity{Principal: domain.Principal{ID: principalID}},
		"account.recovery", "principal", principalID, "ok")
}

// AcceptInvite consumes the invite, sets the local password and logs in.
func (s *Service) AcceptInvite(ctx context.Context, inviteToken, password string, aud domain.Audience) (string, *domain.Identity, error) {
	// Check the invite before spending memory on hashing.
	if _, err := s.InviteInfo(ctx, inviteToken); err != nil {
		return "", nil, err
	}
	if err := checkNewPassword(password); err != nil {
		return "", nil, err
	}
	hash, err := hashPassword(ctx, password)
	if err != nil {
		return "", nil, err
	}
	var token string
	err = s.locked(ctx, nil, func(tx pgx.Tx) error {
		principalID, err := consumeInvite(ctx, tx, HashToken(inviteToken))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO local_credentials(principal_id,password_hash) VALUES($1,$2)
			ON CONFLICT (principal_id) DO UPDATE SET password_hash=$2, failed_count=0, locked_until=NULL,
				public_failed_count=0, public_locked_until=NULL, updated_at=now()`,
			principalID, hash); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, &domain.Identity{Principal: domain.Principal{ID: principalID}},
			"invite.accept", "principal", principalID, "ok"); err != nil {
			return err
		}
		token, err = newSession(ctx, tx, principalID, aud)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return s.withIdentity(ctx, token, aud)
}

// AcceptInviteExternal links a verified external identity to the invited
// account and logs in. inviteHash is HashToken of the invite; the caller has
// verified issuer and subject.
func (s *Service) AcceptInviteExternal(ctx context.Context, inviteHash []byte, issuer, subject string, aud domain.Audience) (string, *domain.Identity, error) {
	if issuer == "" || issuer == "local" || subject == "" {
		return "", nil, domain.ErrInvalid
	}
	var token string
	err := s.locked(ctx, nil, func(tx pgx.Tx) error {
		principalID, err := consumeInvite(ctx, tx, inviteHash)
		if err != nil {
			return err
		}
		var linked string
		// The no-op update makes RETURNING report the existing owner of the pair.
		if err := tx.QueryRow(ctx, `INSERT INTO identity_links(issuer,subject,principal_id) VALUES($1,$2,$3)
			ON CONFLICT (issuer,subject) DO UPDATE SET issuer=EXCLUDED.issuer RETURNING principal_id::text`,
			issuer, subject, principalID).Scan(&linked); err != nil {
			return err
		}
		if linked != principalID {
			return domain.ErrStateConflict.WithMessage(i18n.T("Tento externí účet už je propojený s jiným účtem v Hubu."))
		}
		if err := audit.Write(ctx, tx, &domain.Identity{Principal: domain.Principal{ID: principalID}},
			"invite.accept_external", "principal", principalID, "ok"); err != nil {
			return err
		}
		token, err = newSession(ctx, tx, principalID, aud)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return s.withIdentity(ctx, token, aud)
}

// LoginExternal logs in by a verified (issuer, subject) pair. Names and e-mail
// addresses are never used to find an account.
func (s *Service) LoginExternal(ctx context.Context, issuer, subject string, aud domain.Audience) (string, *domain.Identity, error) {
	var token string
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var principalID string
		err := tx.QueryRow(ctx, `SELECT p.id::text FROM identity_links l JOIN principals p ON p.id=l.principal_id
			WHERE l.issuer=$1 AND l.subject=$2 AND p.status='active' FOR SHARE OF l, p`, issuer, subject).Scan(&principalID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrUnauthorized.WithMessage(i18n.T("Tento účet není s Hubem propojený. Požádejte o pozvánku."))
		}
		if err != nil {
			return err
		}
		token, err = newSession(ctx, tx, principalID, aud)
		return err
	})
	if err != nil {
		return "", nil, err
	}
	return s.withIdentity(ctx, token, aud)
}

// Logout revokes the session behind the token. Unknown tokens are ignored.
func (s *Service) Logout(ctx context.Context, sessionToken string) error {
	_, err := s.pool.Exec(ctx, `UPDATE connections c SET revoked_at=now() FROM tokens t
		WHERE t.connection_id=c.id AND t.token_hash=$1 AND c.kind='session' AND c.revoked_at IS NULL`, HashToken(sessionToken))
	return err
}
