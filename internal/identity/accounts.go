package identity

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"familyhub/internal/audit"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	DefaultInviteTTL = 30 * time.Minute
	maxInviteTTL     = 7 * 24 * time.Hour

	// adminLock serialises account administration, which keeps the "at least
	// one active owner" rule and grant replacement free of races.
	adminLock = 7224190002
)

var principalName = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

var singletonNames = map[domain.SpaceKind]string{
	domain.SpaceParents: i18n.T("Rodiče"),
	domain.SpaceFamily:  i18n.T("Rodina"),
	domain.SpaceHome:    i18n.T("Domácnost"),
	domain.SpaceWork:    i18n.T("Firma"),
}

// administer runs an owner-only change in a serialised transaction. A nil actor
// is the host administrator; anybody else must be an owner in a browser
// session, so that a leaked API token cannot administer the installation.
func (s *Service) administer(ctx context.Context, actor *domain.Identity, op string, fn func(tx pgx.Tx) error) error {
	if actor != nil && (!actor.Principal.IsOwner || actor.ConnectionKind != domain.ConnSession) {
		audit.Denied(ctx, s.pool, actor, op, "", "", domain.ErrForbidden)
		return domain.ErrForbidden
	}
	return s.locked(ctx, actor, fn)
}

// locked runs a change of accounts or logins, one at a time. The actor's session
// is checked again inside, because it may have been revoked while waiting.
func (s *Service) locked(ctx context.Context, actor *domain.Identity, fn func(tx pgx.Tx) error) error {
	return s.inTx(ctx, func(tx pgx.Tx) error {
		// Changes made here take connections and members away.
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", adminLock); err != nil {
			return err
		}
		if err := HoldSession(ctx, tx, actor); err != nil {
			return err
		}
		return fn(tx)
	})
}

type account struct {
	id, name string
	profile  domain.Profile
	isOwner  bool
	status   string
}

func findPrincipal(ctx context.Context, tx pgx.Tx, name string) (a account, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, name, profile, is_owner, status FROM principals WHERE name=$1`, name).
		Scan(&a.id, &a.name, &a.profile, &a.isOwner, &a.status)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, domain.ErrNotFound.WithMessage(i18n.T("Takový účet neexistuje."))
	}
	return a, err
}

func ensureSpace(ctx context.Context, tx pgx.Tx, kind domain.SpaceKind, slug, name string) (sp domain.Space, err error) {
	if _, err = tx.Exec(ctx, `INSERT INTO spaces(kind,slug,name) VALUES($1,$2,$3) ON CONFLICT (slug) DO NOTHING`,
		kind, slug, name); err != nil {
		return sp, err
	}
	err = tx.QueryRow(ctx, `SELECT id::text, kind, slug, name, cloud_consent FROM spaces WHERE slug=$1`, slug).
		Scan(&sp.ID, &sp.Kind, &sp.Slug, &sp.Name, &sp.CloudConsent)
	return sp, err
}

// EnsureSpace returns the singleton space of a kind (parents, family, home,
// work), creating it on first use.
func (s *Service) EnsureSpace(ctx context.Context, kind domain.SpaceKind) (sp domain.Space, err error) {
	name, ok := singletonNames[kind]
	if !ok {
		return sp, domain.ErrInvalid.WithMessage(i18n.T("Tento druh prostoru nelze založit samostatně."))
	}
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		sp, err = ensureSpace(ctx, tx, kind, string(kind), name)
		return err
	})
	return sp, err
}

// setMembership replaces the active grant of a principal in a space.
func setMembership(ctx context.Context, tx pgx.Tx, spaceID, principalID string, role domain.Role) error {
	if _, err := tx.Exec(ctx, `UPDATE memberships SET revoked_at=now()
		WHERE space_id=$1 AND principal_id=$2 AND revoked_at IS NULL`, spaceID, principalID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,$3)`, spaceID, principalID, role)
	return err
}

func validDisplayName(s string) bool {
	return s != "" && utf8.RuneCountInString(s) <= 80 && !strings.ContainsFunc(s, unicode.IsControl)
}

func validateNewPrincipal(in *domain.NewPrincipal) error {
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	if in.DisplayName == "" {
		in.DisplayName = in.Name
	}
	invalid := func(m string) error { return domain.ErrInvalid.WithMessage(m) }
	switch {
	case !principalName.MatchString(in.Name):
		return invalid(i18n.T("Přihlašovací jméno: malá písmena bez diakritiky, číslice, _ a -, nejvýše 32 znaků."))
	case !validDisplayName(in.DisplayName):
		return invalid(i18n.T("Zobrazované jméno může mít nejvýše 80 znaků."))
	case !slices.Contains([]domain.Profile{domain.ProfileAdult, domain.ProfileChild, domain.ProfileVoice, domain.ProfileService, domain.ProfilePanel}, in.Profile):
		return invalid(i18n.T("Neznámý profil."))
	case in.Profile != domain.ProfileAdult && (in.IsOwner || in.HomeRole != ""):
		return invalid(i18n.T("Vlastníkem instalace a role v domácnosti může být jen dospělý."))
	case in.HomeRole != "" && !domain.ValidRole(domain.SpaceHome, in.HomeRole):
		return invalid(i18n.T("Role v domácnosti je home_reader nebo home_admin."))
	case in.Profile != domain.ProfileChild && (len(in.Guardians) > 0 || in.ChildCanWrite):
		return invalid(i18n.T("Rodiče a zápis do dětského prostoru patří jen k dětskému profilu."))
	case in.Profile == domain.ProfileChild && len(in.Guardians) == 0:
		return invalid(i18n.T("Dětský profil potřebuje alespoň jednoho rodiče."))
	}
	return nil
}

func (s *Service) CreatePrincipal(ctx context.Context, actor *domain.Identity, in domain.NewPrincipal) (domain.Principal, error) {
	var p domain.Principal
	if err := validateNewPrincipal(&in); err != nil {
		return p, err
	}
	err := s.administer(ctx, actor, "principal.create", func(tx pgx.Tx) error {
		kind := "human"
		if in.Profile != domain.ProfileAdult && in.Profile != domain.ProfileChild {
			kind = "service"
		}
		p = domain.Principal{Kind: kind, Profile: in.Profile, Name: in.Name, DisplayName: in.DisplayName, IsOwner: in.IsOwner, Status: "active"}
		err := tx.QueryRow(ctx, `INSERT INTO principals(kind,profile,name,display_name,is_owner)
			VALUES($1,$2,$3,$4,$5) RETURNING id::text`, kind, in.Profile, in.Name, in.DisplayName, in.IsOwner).Scan(&p.ID)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.ErrStateConflict.WithMessage(i18n.T("Účet s tímto jménem už existuje."))
		}
		if err != nil {
			return err
		}
		if err := provision(ctx, tx, p.ID, in); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, "principal.create", "principal", p.ID, "ok")
	})
	if err != nil {
		return domain.Principal{}, err
	}
	return p, nil
}

// provision creates the default spaces and grants of a new profile.
func provision(ctx context.Context, tx pgx.Tx, id string, in domain.NewPrincipal) error {
	join := func(kind domain.SpaceKind, slug, name string, principalID string, role domain.Role) error {
		sp, err := ensureSpace(ctx, tx, kind, slug, name)
		if err != nil {
			return err
		}
		return setMembership(ctx, tx, sp.ID, principalID, role)
	}
	shared := func(kind domain.SpaceKind, role domain.Role) error {
		return join(kind, string(kind), singletonNames[kind], id, role)
	}
	if in.Profile == domain.ProfileAdult || in.Profile == domain.ProfileChild {
		if err := join(domain.SpacePrivate, "private:"+in.Name, i18n.T("Soukromé – ")+in.DisplayName, id, domain.RoleOwner); err != nil {
			return err
		}
	}
	switch in.Profile {
	case domain.ProfileAdult:
		if err := shared(domain.SpaceParents, domain.RoleParent); err != nil {
			return err
		}
		if err := shared(domain.SpaceFamily, domain.RoleParent); err != nil {
			return err
		}
		if in.HomeRole != "" {
			return shared(domain.SpaceHome, in.HomeRole)
		}
	case domain.ProfileChild:
		sp, err := ensureSpace(ctx, tx, domain.SpaceChild, "child:"+in.Name, i18n.T("Dítě – ")+in.DisplayName)
		if err != nil {
			return err
		}
		role := domain.RoleChildReader
		if in.ChildCanWrite {
			role = domain.RoleChildEditor
		}
		if err := setMembership(ctx, tx, sp.ID, id, role); err != nil {
			return err
		}
		for _, name := range in.Guardians {
			g, err := findPrincipal(ctx, tx, name)
			if err != nil {
				return err
			}
			if g.profile != domain.ProfileAdult || g.status != "active" {
				return domain.ErrInvalid.WithMessage(i18n.T("Rodičem může být jen aktivní dospělý účet."))
			}
			if err := setMembership(ctx, tx, sp.ID, g.id, domain.RoleGuardian); err != nil {
				return err
			}
		}
		return shared(domain.SpaceFamily, domain.RoleMember)
	case domain.ProfileVoice:
		return shared(domain.SpaceFamily, domain.RoleVoice)
	case domain.ProfilePanel:
		return shared(domain.SpaceFamily, domain.RolePanel)
	}
	return nil
}

func (s *Service) ListPrincipals(ctx context.Context, actor *domain.Identity) ([]domain.Principal, error) {
	if actor != nil && !actor.Principal.IsOwner {
		return nil, domain.ErrForbidden
	}
	rows, err := s.pool.Query(ctx, `SELECT id::text, kind, profile, name, display_name, is_owner, status, allowed_tools, revoked_at
		FROM principals ORDER BY name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p domain.Principal, err error) {
		err = r.Scan(&p.ID, &p.Kind, &p.Profile, &p.Name, &p.DisplayName, &p.IsOwner, &p.Status, &p.AllowedTools, &p.RevokedAt)
		return
	})
}

func (s *Service) SetPrincipalStatus(ctx context.Context, actor *domain.Identity, name, status string) error {
	if status != "active" && status != "disabled" {
		return domain.ErrInvalid.WithMessage(i18n.T("Stav účtu je active nebo disabled."))
	}
	return s.administer(ctx, actor, "principal."+status, func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, name)
		if err != nil {
			return err
		}
		if status == "disabled" && p.isOwner {
			var others int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM principals WHERE is_owner AND status='active' AND id<>$1`, p.id).Scan(&others); err != nil {
				return err
			}
			if others == 0 {
				return domain.ErrStateConflict.WithMessage(i18n.T("Musí zůstat alespoň jeden aktivní vlastník."))
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE principals SET status=$2,
			revoked_at=CASE WHEN $2='disabled' THEN now() END WHERE id=$1`, p.id, status); err != nil {
			return err
		}
		if status == "disabled" {
			for _, q := range []string{
				`UPDATE connections SET revoked_at=now() WHERE principal_id=$1 AND revoked_at IS NULL`,
				`UPDATE invites SET used_at=now() WHERE principal_id=$1 AND used_at IS NULL`,
				`DELETE FROM oauth_codes WHERE principal_id=$1 AND used_at IS NULL`,
			} {
				if _, err := tx.Exec(ctx, q, p.id); err != nil {
					return err
				}
			}
		}
		return audit.Write(ctx, tx, actor, "principal."+status, "principal", p.id, "ok")
	})
}

var knownTools = []string{
	domain.ToolWhoami, domain.ToolMemorySearch, domain.ToolMemorySave, domain.ToolMemoryUpdate,
	domain.ToolTaskCreate, domain.ToolTaskGet, domain.ToolTaskList, domain.ToolHomeRead, domain.ToolWorkInvoices,
}

func (s *Service) SetAllowedTools(ctx context.Context, actor *domain.Identity, name string, tools []string) error {
	for _, t := range tools {
		if !slices.Contains(knownTools, t) && !domain.KnownModuleTool(t) {
			return domain.ErrInvalid.WithMessage(i18n.T("Neznámý nástroj."))
		}
	}
	return s.administer(ctx, actor, "principal.tools", func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, name)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, p.id, tools); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, "principal.tools", "principal", p.id, "ok")
	})
}

// roleFits keeps grants inside what a profile may ever hold.
func roleFits(p account, kind domain.SpaceKind, slug string, role domain.Role) bool {
	if !domain.ValidRole(kind, role) {
		return false
	}
	// A private space belongs to one person; not even the installation owner
	// can give anybody else access to it.
	if kind == domain.SpacePrivate {
		return slug == "private:"+p.name
	}
	switch p.profile {
	case domain.ProfileAdult:
		return role != domain.RoleMember && role != domain.RoleVoice && role != domain.RolePanel &&
			role != domain.RoleChildReader && role != domain.RoleChildEditor
	case domain.ProfileChild:
		return role == domain.RoleMember ||
			((role == domain.RoleChildReader || role == domain.RoleChildEditor) && slug == "child:"+p.name)
	case domain.ProfileVoice:
		return role == domain.RoleVoice
	case domain.ProfilePanel:
		return role == domain.RolePanel
	case domain.ProfileService:
		return role == domain.RoleHomeReader || role == domain.RoleWorkReader
	}
	return false
}

func findSpace(ctx context.Context, tx pgx.Tx, slug string) (sp domain.Space, err error) {
	err = tx.QueryRow(ctx, `SELECT id::text, kind, slug, name, cloud_consent FROM spaces WHERE slug=$1`, slug).
		Scan(&sp.ID, &sp.Kind, &sp.Slug, &sp.Name, &sp.CloudConsent)
	if errors.Is(err, pgx.ErrNoRows) {
		return sp, domain.ErrNotFound.WithMessage(i18n.T("Takový prostor neexistuje."))
	}
	return sp, err
}

func (s *Service) Grant(ctx context.Context, actor *domain.Identity, principal, space string, role domain.Role) error {
	return s.administer(ctx, actor, "grant.add", func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, principal)
		if err != nil {
			return err
		}
		var sp domain.Space
		if name, ok := singletonNames[domain.SpaceKind(space)]; ok {
			sp, err = ensureSpace(ctx, tx, domain.SpaceKind(space), space, name)
		} else {
			sp, err = findSpace(ctx, tx, space)
		}
		if err != nil {
			return err
		}
		if !roleFits(p, sp.Kind, sp.Slug, role) {
			return domain.ErrInvalid.WithMessage(i18n.T("Tuto roli nelze danému účtu v tomto prostoru přidělit."))
		}
		if err := setMembership(ctx, tx, sp.ID, p.id, role); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, "grant.add", "space", sp.ID, "ok")
	})
}

func (s *Service) RevokeGrant(ctx context.Context, actor *domain.Identity, principal, space string) error {
	return s.administer(ctx, actor, "grant.revoke", func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, principal)
		if err != nil {
			return err
		}
		sp, err := findSpace(ctx, tx, space)
		if err != nil {
			return err
		}
		if sp.Slug == "private:"+p.name {
			return domain.ErrStateConflict.WithMessage(i18n.T("Vlastní soukromý prostor nelze odebrat. Zakažte účet."))
		}
		tag, err := tx.Exec(ctx, `UPDATE memberships SET revoked_at=now()
			WHERE space_id=$1 AND principal_id=$2 AND revoked_at IS NULL`, sp.ID, p.id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrNotFound.WithMessage(i18n.T("Účet v tomto prostoru žádnou roli nemá."))
		}
		return audit.Write(ctx, tx, actor, "grant.revoke", "space", sp.ID, "ok")
	})
}

func (s *Service) ListSpaces(ctx context.Context, actor *domain.Identity) ([]domain.SpaceMembers, error) {
	if actor != nil && !actor.Principal.IsOwner {
		return nil, domain.ErrForbidden
	}
	rows, err := s.pool.Query(ctx, `SELECT s.id::text, s.kind, s.slug, s.name, s.cloud_consent, p.name, m.role
		FROM spaces s
		LEFT JOIN memberships m ON m.space_id=s.id AND m.revoked_at IS NULL
		LEFT JOIN principals p ON p.id=m.principal_id
		ORDER BY s.slug, p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SpaceMembers
	for rows.Next() {
		var sp domain.Space
		var name, role *string
		if err := rows.Scan(&sp.ID, &sp.Kind, &sp.Slug, &sp.Name, &sp.CloudConsent, &name, &role); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Space.ID != sp.ID {
			out = append(out, domain.SpaceMembers{Space: sp})
		}
		if name != nil {
			last := &out[len(out)-1]
			last.Members = append(last.Members, struct {
				Name string      `json:"name"`
				Role domain.Role `json:"role"`
			}{*name, domain.Role(*role)})
		}
	}
	return out, rows.Err()
}

// consentRole is who decides about sending a space's content to cloud models.
// Work has no entry: only the host administrator can change it.
var consentRole = map[domain.SpaceKind]domain.Role{
	domain.SpacePrivate: domain.RoleOwner,
	domain.SpaceParents: domain.RoleParent,
	domain.SpaceFamily:  domain.RoleParent,
	domain.SpaceChild:   domain.RoleGuardian,
	domain.SpaceHome:    domain.RoleHomeAdmin,
}

func (s *Service) SetCloudConsent(ctx context.Context, actor *domain.Identity, space string, consent bool) error {
	const op = "space.cloud_consent"
	return s.locked(ctx, actor, func(tx pgx.Tx) error {
		sp, err := findSpace(ctx, tx, space)
		if err != nil {
			return err
		}
		if actor != nil {
			var role domain.Role
			err := tx.QueryRow(ctx, `SELECT role FROM memberships WHERE space_id=$1 AND principal_id=$2 AND revoked_at IS NULL`,
				sp.ID, actor.Principal.ID).Scan(&role)
			if errors.Is(err, pgx.ErrNoRows) {
				audit.Denied(ctx, s.pool, actor, op, "space", sp.ID, domain.ErrNotFound)
				return domain.ErrNotFound
			}
			if err != nil {
				return err
			}
			if actor.ConnectionKind != domain.ConnSession || role != consentRole[sp.Kind] {
				audit.Denied(ctx, s.pool, actor, op, "space", sp.ID, domain.ErrForbidden)
				return domain.ErrForbidden
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE spaces SET cloud_consent=$2 WHERE id=$1`, sp.ID, consent); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, op, "space", sp.ID, "ok")
	})
}

func (s *Service) CreateInvite(ctx context.Context, actor *domain.Identity, principal string, ttl time.Duration) (string, time.Time, error) {
	if ttl <= 0 {
		ttl = DefaultInviteTTL
	}
	ttl = min(ttl, maxInviteTTL)
	token := NewToken("hubi_")
	var expires time.Time
	err := s.administer(ctx, actor, "invite.create", func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, principal)
		if err != nil {
			return err
		}
		if p.status != "active" {
			return domain.ErrStateConflict.WithMessage(i18n.T("Účet je zakázaný."))
		}
		// An invite resets the login. From the browser that would let the owner
		// take over somebody else's account and read their private records, and
		// a stolen session of the owner replace the owner's own password.
		if actor != nil {
			var enrolled bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM local_credentials WHERE principal_id=$1)
				OR EXISTS(SELECT 1 FROM identity_links WHERE principal_id=$1)`, p.id).Scan(&enrolled); err != nil {
				return err
			}
			if enrolled {
				if actor.Principal.ID == p.id {
					return domain.ErrForbidden.WithMessage(i18n.T("Odkaz na obnovu vlastního přihlášení z prohlížeče vytvořit nejde. Heslo změníte se znalostí starého na stránce Připojení, jinak pomůže správce počítače: ./hub invite ") + p.name)
				}
				return domain.ErrForbidden.WithMessage(i18n.T("Účet už má nastavené přihlášení. Obnovu může provést jen správce hostitele."))
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE invites SET used_at=now() WHERE principal_id=$1 AND used_at IS NULL`, p.id); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO invites(token_hash,principal_id,expires_at)
			VALUES($1,$2,now()+make_interval(secs => $3)) RETURNING expires_at`,
			HashToken(token), p.id, ttl.Seconds()).Scan(&expires); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, "invite.create", "principal", p.id, "ok")
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// ListConnections returns live connections. An empty principal means the
// caller's own, or everybody's for the host administrator.
func (s *Service) ListConnections(ctx context.Context, actor *domain.Identity, principal string) ([]domain.Connection, error) {
	if actor != nil {
		if principal == "" {
			principal = actor.Principal.Name
		}
		if principal != actor.Principal.Name && !actor.Principal.IsOwner {
			return nil, domain.ErrForbidden
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT c.id::text, c.principal_id::text, c.kind, c.client_name, c.audience,
			c.created_at, c.last_used_at, c.revoked_at
		FROM connections c JOIN principals p ON p.id=c.principal_id
		WHERE ($1='' OR p.name=$1) AND c.revoked_at IS NULL
		  AND (c.kind<>'session' OR EXISTS(SELECT 1 FROM tokens t WHERE t.connection_id=c.id AND t.expires_at>now()))
		ORDER BY c.created_at DESC, c.id`, principal)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c domain.Connection, err error) {
		err = r.Scan(&c.ID, &c.PrincipalID, &c.Kind, &c.ClientName, &c.Audience, &c.CreatedAt, &c.LastUsedAt, &c.RevokedAt)
		return
	})
}

func (s *Service) RevokeConnection(ctx context.Context, actor *domain.Identity, connectionID string) error {
	const op = "connection.revoke"
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		var owner string
		err := tx.QueryRow(ctx, `SELECT principal_id::text FROM connections WHERE id::text=$1 FOR UPDATE`, connectionID).Scan(&owner)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		allowed := err == nil && (actor == nil || actor.Principal.ID == owner ||
			(actor.Principal.IsOwner && actor.ConnectionKind == domain.ConnSession))
		if !allowed {
			// Unknown and foreign connections look the same.
			audit.Denied(ctx, s.pool, actor, op, "connection", "", domain.ErrNotFound)
			return domain.ErrNotFound
		}
		if _, err := tx.Exec(ctx, `UPDATE connections SET revoked_at=coalesce(revoked_at,now()) WHERE id::text=$1`, connectionID); err != nil {
			return err
		}
		return audit.Write(ctx, tx, actor, op, "connection", connectionID, "ok")
	})
}

// CreatePAT issues a personal token for the private listener. Only the person
// themself (in a browser session) or the host administrator may create one. A
// wall panel cannot sign in, so the owner creates its token.
func (s *Service) CreatePAT(ctx context.Context, actor *domain.Identity, principal, name string) (string, domain.Connection, error) {
	var c domain.Connection
	name = strings.TrimSpace(name)
	if !validDisplayName(name) {
		return "", c, domain.ErrInvalid.WithMessage(i18n.T("Zadejte název tokenu (nejvýše 80 znaků)."))
	}
	other := actor != nil && actor.Principal.Name != principal
	if actor != nil && (actor.ConnectionKind != domain.ConnSession || (other && !actor.Principal.IsOwner)) {
		audit.Denied(ctx, s.pool, actor, "token.create", "", "", domain.ErrForbidden)
		return "", c, domain.ErrForbidden
	}
	token := NewToken("hubp_")
	err := s.locked(ctx, actor, func(tx pgx.Tx) error {
		p, err := findPrincipal(ctx, tx, principal)
		if err != nil {
			return err
		}
		if other && p.profile != domain.ProfilePanel {
			return domain.ErrForbidden
		}
		if p.status != "active" {
			return domain.ErrStateConflict.WithMessage(i18n.T("Účet je zakázaný."))
		}
		c = domain.Connection{PrincipalID: p.id, Kind: domain.ConnPAT, ClientName: name, Audience: domain.AudiencePrivate}
		if err := tx.QueryRow(ctx, `INSERT INTO connections(principal_id,kind,client_name,audience)
			VALUES($1,'pat',$2,'private') RETURNING id::text, created_at`, p.id, name).Scan(&c.ID, &c.CreatedAt); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind) VALUES($1,$2,'access')`,
			HashToken(token), c.ID); err != nil {
			return fmt.Errorf(i18n.T("uložení tokenu: %w"), err)
		}
		return audit.Write(ctx, tx, actor, "token.create", "connection", c.ID, "ok")
	})
	if err != nil {
		return "", domain.Connection{}, err
	}
	return token, c, nil
}
