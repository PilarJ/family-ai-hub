package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	"familyhub/internal/apps"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
	"familyhub/internal/netguard"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ServerInput is what the owner enters.
type ServerInput struct {
	Slug, Name   string
	Kind         string // remote | app
	URL          string
	AllowPrivate bool // a local address, also without HTTPS
	// AllowWiderResource confirms tokens valid for a parent of the address.
	AllowWiderResource bool
	Auth               string // none | bearer | header | oauth
	Header             string // name of the header for Auth "header"
	AccountMode        string // household | member
	TimeoutSeconds     int    // 0 = 30
	// ClientID and ClientSecret of a client the owner registered himself.
	ClientID, ClientSecret string
}

// Server is one row of the list.
type Server struct {
	ID, Slug, Name, Kind, URL, Auth, Header, AccountMode string
	AllowPrivate, AllowWiderResource, Enabled            bool
	TimeoutSeconds                                       int
	Tools, Pending                                       int // tools known and waiting for a decision
	// ClientLost: the stored OAuth client cannot be read; SetClient.
	ClientLost, ClientManual bool // a manual one is the owner's own
	// ClientIssuer is the authorization server the owner's client is bound to;
	// empty until the first link.
	ClientIssuer string
}

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)

// AddServer stores a server. Nothing is offered until its tools are read,
// allowed and granted.
func (s *Service) AddServer(ctx context.Context, actor *domain.Identity, in ServerInput) (string, error) {
	if err := owner(actor); err != nil {
		return "", err
	}
	invalid := func(m string) (string, error) { return "", domain.ErrInvalid.WithMessage(m) }
	in.Name = strings.TrimSpace(in.Name)
	_, urlErr := netguard.ParseURL(in.URL)
	switch {
	case !slugPattern.MatchString(in.Slug):
		return invalid(i18n.T("Zkratka je z malých písmen a číslic, začíná písmenem a má nejvýš 24 znaků."))
	case in.Name == "" || utf8.RuneCountInString(in.Name) > 100:
		return invalid(i18n.T("Název je povinný a má nejvýš 100 znaků."))
	case in.Kind != gwapi.KindRemote:
		// A local app comes from AddApp: it may use local addresses.
		return invalid(i18n.T("Druh serveru je remote; místní aplikace se přidává zvlášť."))
	case urlErr != nil:
		return invalid(i18n.T("Adresa musí být úplná adresa http nebo https bez jména a hesla."))
	case in.Auth != gwapi.AuthNone && in.Auth != gwapi.AuthBearer && in.Auth != gwapi.AuthHeader && in.Auth != gwapi.AuthOAuth:
		return invalid(i18n.T("Přihlášení je none, bearer, header nebo oauth."))
	case in.Auth == gwapi.AuthHeader && (in.Header == "" || len(in.Header) > 128):
		return invalid(i18n.T("Zadejte název hlavičky."))
	case in.TimeoutSeconds < 0 || in.TimeoutSeconds > gwapi.MaxTimeout:
		return invalid(i18n.T("Časový limit je nejvýš 120 sekund."))
	case len(in.ClientID) > 2048 || len(in.ClientSecret) > 2048:
		return invalid(i18n.T("Údaje klienta jsou příliš dlouhé."))
	}
	if in.Auth == gwapi.AuthNone {
		in.AccountMode = "household"
	}
	if in.AccountMode != "household" && in.AccountMode != "member" {
		return invalid(i18n.T("Účet je společný (household) nebo vlastní (member)."))
	}
	if in.Auth != gwapi.AuthHeader {
		in.Header = ""
	}
	id := newID()
	var client []byte
	if in.Auth == gwapi.AuthOAuth && in.ClientID != "" {
		var err error
		info := &oauth.ClientInfo{ClientID: in.ClientID, ClientSecret: in.ClientSecret}
		if client, err = s.seal(secret{Client: info, Manual: true}, "server", id); err != nil {
			return "", err
		}
	}
	_, err := s.pool.Exec(ctx, `INSERT INTO mcp_servers(id,slug,name,kind,url,allow_private,allow_wider_resource,
		auth_kind,header_name,account_mode,timeout_seconds,client_sealed) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
		id, in.Slug, in.Name, in.Kind, in.URL, in.AllowPrivate, in.AllowWiderResource,
		in.Auth, in.Header, in.AccountMode, in.TimeoutSeconds, client)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return "", domain.ErrStateConflict.WithMessage(i18n.T("Server s touto zkratkou už existuje."))
	}
	if err != nil {
		return "", err
	}
	s.audit(ctx, actor, "mcp.server.add", "mcp_server", id, nil)
	return id, nil
}

type serverRow struct {
	Server
	client []byte
	// revision of a local app that runs behind the Hub's bridge, 0 otherwise
	revision int
}

// target is how the gateway reaches the server. The bridge is believed only
// while the helper says that this very version of the app runs: until then
// something else may answer, such as the container of an earlier definition.
func (s *Service) target(ctx context.Context, r *serverRow) gwapi.Target {
	t := r.address()
	if r.revision > 0 && s.cfg.AppDir != "" {
		status := s.statuses(ctx)[r.ID]
		t.Bridged = status.State == apps.StateRunning && status.Revision == r.revision
	}
	return t
}

func (r *serverRow) address() gwapi.Target {
	return gwapi.Target{ServerID: r.ID, Kind: r.Kind, URL: r.URL, AllowPrivate: r.AllowPrivate, TimeoutSeconds: r.TimeoutSeconds}
}

const serverColumns = `s.id::text, s.slug, s.name, s.kind, s.url, s.auth_kind, s.header_name, s.account_mode,
	s.allow_private, s.allow_wider_resource, s.enabled, s.timeout_seconds, s.client_sealed, coalesce(s.client_issuer,''),
	coalesce((SELECT a.revision FROM mcp_apps a WHERE a.server_id=s.id AND a.definition->>'kind'<>'http'), 0)`

func (r *serverRow) fields() []any {
	return []any{&r.ID, &r.Slug, &r.Name, &r.Kind, &r.URL, &r.Auth, &r.Header, &r.AccountMode,
		&r.AllowPrivate, &r.AllowWiderResource, &r.Enabled, &r.TimeoutSeconds, &r.client, &r.ClientIssuer, &r.revision}
}

func (s *Service) server(ctx context.Context, id string) (*serverRow, error) {
	if err := uuid(id); err != nil {
		return nil, err
	}
	var r serverRow
	err := s.pool.QueryRow(ctx, `SELECT `+serverColumns+` FROM mcp_servers s WHERE s.id=$1`, id).Scan(r.fields()...)
	return &r, notFound(err)
}

// Servers lists all servers for the owner.
func (s *Service) Servers(ctx context.Context, actor *domain.Identity) ([]Server, error) {
	if err := owner(actor); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT `+serverColumns+`,
		(SELECT count(*) FROM mcp_tools t WHERE t.server_id=s.id AND t.present),
		(SELECT count(*) FROM mcp_tools t WHERE t.server_id=s.id AND t.present AND t.state='pending')
		FROM mcp_servers s ORDER BY s.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Server, error) {
		var r serverRow
		err := row.Scan(append(r.fields(), &r.Tools, &r.Pending)...)
		if err == nil && r.client != nil {
			v, lost := s.open(r.client, "server", r.ID)
			r.ClientLost, r.ClientManual = lost != nil, v.Manual
		}
		return r.Server, err
	})
}

// SetClient stores a client the owner registered himself at the server's
// authorization server, in place of what was stored. The server it is bound to
// stays: only removing the server changes that.
func (s *Service) SetClient(ctx context.Context, actor *domain.Identity, id, clientID, clientSecret string) error {
	if err := owner(actor); err != nil {
		return err
	}
	server, err := s.server(ctx, id)
	if err != nil {
		return err
	}
	switch {
	case server.Kind != gwapi.KindRemote || server.Auth != gwapi.AuthOAuth:
		return domain.ErrInvalid.WithMessage(i18n.T("Údaje klienta má jen server s přihlášením."))
	case clientID == "" || len(clientID) > 2048 || len(clientSecret) > 2048:
		return domain.ErrInvalid.WithMessage(i18n.T("Zadejte ID klienta (a tajemství, pokud ho server vydal), nejvýše 2048 znaků."))
	}
	// What was registered before tells the server, if nothing has yet.
	var before secret
	if server.client != nil {
		before, _ = s.open(server.client, "server", server.ID) // unreadable: nothing to learn
	}
	sealed, err := s.seal(secret{Client: &oauth.ClientInfo{ClientID: clientID, ClientSecret: clientSecret}, Manual: true}, "server", server.ID)
	if err != nil {
		return err
	}
	return s.change(ctx, actor, "mcp.server.update", "mcp_server", server.ID, `UPDATE mcp_servers SET client_sealed=$2,
		client_issuer=coalesce(client_issuer, nullif($3,'')) WHERE id=$1`, server.ID, sealed, before.Issuer)
}

// SetServerEnabled stops or resumes offering a server, at once.
func (s *Service) SetServerEnabled(ctx context.Context, actor *domain.Identity, id string, enabled bool) error {
	err := s.change(ctx, actor, "mcp.server.enabled", "mcp_server", id, `UPDATE mcp_servers SET enabled=$2 WHERE id=$1`, id, enabled)
	if err != nil || s.cfg.AppDir == "" {
		return err
	}
	// A blocked local app is also stopped; this needs no gateway.
	needed := ""
	if enabled {
		needed = id
	}
	return s.writeApps(ctx, needed)
}

// RemoveServer deletes the server, its accounts, tools and permissions. Tokens
// are queued for revocation.
func (s *Service) RemoveServer(ctx context.Context, actor *domain.Identity, id string) error {
	if err := owner(actor); err != nil {
		return err
	}
	server, err := s.server(ctx, id)
	if err != nil {
		return err
	}
	if server.Kind == gwapi.KindApp {
		return domain.ErrStateConflict.WithMessage(i18n.T("Místní aplikaci odeberte jako aplikaci, aby se zastavil i její kontejner."))
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_confirmations SET state='canceled' WHERE state='waiting'
			AND tool_id IN (SELECT id FROM mcp_tools WHERE server_id=$1)`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM mcp_servers WHERE id=$1`, id)
		return err
	})
	s.audit(ctx, actor, "mcp.server.remove", "mcp_server", id, err)
	return err
}

// change runs one statement of the owner that must hit a row.
func (s *Service) change(ctx context.Context, actor *domain.Identity, op, objType, id, sql string, args ...any) error {
	if err := owner(actor); err != nil {
		return err
	}
	if err := uuid(id); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, sql, args...)
	if err == nil && tag.RowsAffected() == 0 {
		err = domain.ErrNotFound
	}
	s.audit(ctx, actor, op, objType, id, err)
	return err
}

// SyncResult says what reading the tools of a server found.
type SyncResult struct {
	Tools, Added, Changed, Removed, Skipped int
	Truncated                               bool
}

// TestServer connects with the owner's own or the household account and reads
// the tools. New and changed tools wait for a decision.
func (s *Service) TestServer(ctx context.Context, actor *domain.Identity, id string) (*SyncResult, error) {
	if err := owner(actor); err != nil {
		return nil, err
	}
	server, err := s.server(ctx, id)
	if err != nil {
		return nil, err
	}
	release, err := s.enter(ctx, server.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	auth, _, err := s.credential(ctx, server, actor.Principal.ID)
	if err != nil {
		return nil, err
	}
	list, err := s.gw.Tools(ctx, gwapi.ToolsRequest{Target: s.target(ctx, server), Auth: auth})
	s.audit(ctx, actor, "mcp.server.test", "mcp_server", id, err)
	if err != nil {
		return nil, gatewayError(err)
	}
	out := &SyncResult{Tools: len(list.Tools), Skipped: list.Skipped, Truncated: list.Truncated}
	return out, pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		// One sync of a server at a time.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM mcp_servers WHERE id=$1 FOR UPDATE`, id); err != nil {
			return err
		}
		known := map[string]string{}
		rows, err := tx.Query(ctx, `SELECT name, fingerprint FROM mcp_tools WHERE server_id=$1 AND present`, id)
		if err != nil {
			return err
		}
		var name, fingerprint string
		if _, err := pgx.ForEachRow(rows, []any{&name, &fingerprint}, func() error { known[name] = fingerprint; return nil }); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_tools SET present=false WHERE server_id=$1`, id); err != nil {
			return err
		}
		for _, t := range list.Tools {
			fp := t.Fingerprint()
			switch before, ok := known[t.Name]; {
			case !ok:
				out.Added++
			case before != fp:
				out.Changed++
			}
			delete(known, t.Name)
			if _, err := tx.Exec(ctx, `INSERT INTO mcp_tools(server_id,name,exposed,description,input_schema,source_digest,
				read_only_hint,destructive_hint,fingerprint) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)
				ON CONFLICT (server_id,name) DO UPDATE SET description=excluded.description, input_schema=excluded.input_schema,
				source_digest=excluded.source_digest, read_only_hint=excluded.read_only_hint,
				destructive_hint=excluded.destructive_hint, fingerprint=excluded.fingerprint, present=true,
				state=CASE WHEN mcp_tools.state='allowed' AND mcp_tools.approved_fingerprint<>excluded.fingerprint
					THEN 'pending' ELSE mcp_tools.state END`,
				id, t.Name, exposedName(server.Slug, t.Name), t.Description, string(t.InputSchema), t.SourceDigest,
				t.ReadOnlyHint, t.DestructiveHint, fp); err != nil {
				return err
			}
		}
		out.Removed = len(known)
		return nil
	})
}

const maxExposed = 64

// exposedName is how AI clients see a tool: "<slug>__<tool>", at most 64 safe
// characters. A name that had to be altered gets a part of its hash, so two
// tools never share a name.
func exposedName(slug, name string) string {
	safe := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return '_'
	}, name)
	full := slug + "__" + safe
	if safe == name && len(full) <= maxExposed {
		return full
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "_" + hex.EncodeToString(sum[:4])
	return full[:min(len(full), maxExposed-len(suffix))] + suffix
}

// Tool classes.
const (
	ClassRead   = "read"
	ClassChange = "change"
	ClassOrder  = "order" // order or payment: a person confirms every call
)

// Tool is what the owner decides about.
type Tool struct {
	ID, Name, Exposed, Description string
	InputSchema                    json.RawMessage
	Fingerprint                    string // hand it back to Approve
	Class                          string // "" until the owner decides
	State                          string // pending | allowed | blocked
	Present                        bool   // the server still offers it
	ReadOnlyHint, DestructiveHint  bool   // the server's claims
	Warning                        string
	Grants                         []string // names of members
	// Changed: the definition is no longer the one approved before.
	Changed             bool
	ApprovedDescription string
	ApprovedSchema      json.RawMessage
}

// DescriptionForAI is the description of a tool as AI clients get it.
func DescriptionForAI(server, class, description string) string {
	out := i18n.T("[Cizí server ") + invisible.Clean(server) + "] "
	if class == ClassOrder {
		out += i18n.T("Objednávka: nic se neodešle, dokud ji člověk nepotvrdí v Hubu. ")
	}
	return out + description
}

// Warning points at a class that contradicts what the server itself says. The
// claims never set the class, and they can be wrong in both directions: a tool
// that calls itself read-only and orders cannot be recognised.
func Warning(class string, readOnly, destructive bool) string {
	switch {
	case class == ClassRead && destructive:
		return i18n.T("Server uvádí, že nástroj maže nebo přepisuje data, ale je zařazen jako čtení a spustí se bez potvrzení.")
	case class == ClassRead && !readOnly:
		return i18n.T("Server nezaručuje, že nástroj jen čte. Jako čtení se spouští bez potvrzení; ověřte, že nic neobjedná ani nezmění.")
	case class == ClassChange && destructive:
		return i18n.T("Server uvádí, že nástroj může mazat nebo přepisovat data. Jako změna se spouští bez potvrzení; objednávky a platby zařaďte jako objednávku.")
	}
	return ""
}

// Tools lists the tools of a server with the permissions.
func (s *Service) Tools(ctx context.Context, actor *domain.Identity, serverID string) ([]Tool, error) {
	if err := owner(actor); err != nil {
		return nil, err
	}
	if _, err := s.server(ctx, serverID); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `SELECT t.id::text, t.name, t.exposed, t.description, t.input_schema, t.fingerprint,
		coalesce(t.class,''), t.state, t.present, t.read_only_hint, t.destructive_hint,
		ARRAY(SELECT p.name FROM mcp_grants g JOIN principals p ON p.id=g.principal_id WHERE g.tool_id=t.id ORDER BY p.name),
		t.approved_fingerprint<>'' AND t.approved_fingerprint<>t.fingerprint, t.approved_description, t.approved_schema
		FROM mcp_tools t WHERE t.server_id=$1 ORDER BY t.present DESC, t.name`, serverID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (t Tool, err error) {
		var schema, approved string
		err = row.Scan(&t.ID, &t.Name, &t.Exposed, &t.Description, &schema, &t.Fingerprint, &t.Class, &t.State,
			&t.Present, &t.ReadOnlyHint, &t.DestructiveHint, &t.Grants,
			&t.Changed, &t.ApprovedDescription, &approved)
		t.ApprovedSchema = json.RawMessage(approved)
		t.InputSchema = json.RawMessage(schema)
		t.Warning = Warning(t.Class, t.ReadOnlyHint, t.DestructiveHint)
		return t, err
	})
}

// Approve allows the definition the owner has seen, with the class he chose.
func (s *Service) Approve(ctx context.Context, actor *domain.Identity, toolID, class, fingerprint string) error {
	if class != ClassRead && class != ClassChange && class != ClassOrder {
		return domain.ErrInvalid.WithMessage(i18n.T("Třída nástroje je čtení, změna nebo objednávka."))
	}
	err := s.change(ctx, actor, "mcp.tool.approve", "mcp_tool", toolID, `UPDATE mcp_tools SET class=$2, state='allowed',
		approved_fingerprint=fingerprint, approved_description=description, approved_schema=input_schema WHERE id=$1 AND fingerprint=$3 AND present`, toolID, class, fingerprint)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ErrStateConflict.WithMessage(i18n.T("Nástroj se mezitím změnil. Načtěte ho znovu a zkontrolujte."))
	}
	return err
}

// Block refuses a tool until the owner allows it again.
func (s *Service) Block(ctx context.Context, actor *domain.Identity, toolID string) error {
	return s.change(ctx, actor, "mcp.tool.block", "mcp_tool", toolID, `UPDATE mcp_tools SET state='blocked' WHERE id=$1`, toolID)
}

// SetGrant gives or takes the right of one member to one tool. The voice device
// can only get tools that read.
func (s *Service) SetGrant(ctx context.Context, actor *domain.Identity, toolID, member string, granted bool) error {
	if err := owner(actor); err != nil {
		return err
	}
	if err := uuid(toolID); err != nil {
		return err
	}
	var principalID, profile, class string
	err := s.pool.QueryRow(ctx, `SELECT p.id::text, p.profile, coalesce(t.class,'') FROM principals p, mcp_tools t
		WHERE p.name=$1 AND p.status='active' AND t.id=$2`, member, toolID).Scan(&principalID, &profile, &class)
	if err != nil {
		return notFound(err)
	}
	if granted {
		if profile == string(domain.ProfileService) || profile == string(domain.ProfileVoice) && class != ClassRead {
			return domain.ErrForbidden.WithMessage(i18n.T("Hlasové zařízení může dostat jen nástroje pro čtení, služby žádné."))
		}
		_, err = s.pool.Exec(ctx, `INSERT INTO mcp_grants(tool_id,principal_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, toolID, principalID)
	} else {
		_, err = s.pool.Exec(ctx, `DELETE FROM mcp_grants WHERE tool_id=$1 AND principal_id=$2`, toolID, principalID)
	}
	op := "mcp.grant.remove"
	if granted {
		op = "mcp.grant.add"
	}
	s.audit(ctx, actor, op, "mcp_tool", toolID, err)
	return err
}
