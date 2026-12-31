package connect

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"familyhub/internal/apps"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Local apps: the Hub only records what the owner wants; the helper on the host
// runs it and reports back through files in settings/host.

// AppInput is what the owner enters. Secrets holds the values of the names in
// the definition; in an update a missing one is kept.
type AppInput struct {
	Definition apps.Definition
	Secrets    map[string]string
}

// App is one local app for the settings page.
type App struct {
	ServerID   string
	Definition apps.Definition
	Wanted     string // running | stopped | removed
	Revision   int
	// Status is what the helper reported last; its State is "" before the first
	// report. It is current only when its Revision equals the one wanted.
	Status apps.Status
	// SecretsLost: what is stored cannot be read; every value has to be entered
	// again.
	SecretsLost bool
}

var errNoApps = domain.ErrUnavailable.WithMessage(i18n.T("Místní aplikace v této instalaci nejde spouštět."))

func (s *Service) appOwner(actor *domain.Identity) error {
	if err := owner(actor); err != nil {
		return err
	}
	if s.cfg.AppDir == "" {
		return errNoApps
	}
	return nil
}

func randomKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// appSecrets takes the values named by the definition from the input, or keeps
// the stored ones.
func appSecrets(in AppInput, old apps.Secrets) (apps.Secrets, error) {
	d := in.Definition
	if err := d.Check(); err != nil {
		return apps.Secrets{}, domain.ErrInvalid.WithMessage(err.Error())
	}
	out := old
	out.Env = map[string]string{}
	for name := range in.Secrets {
		if !slices.Contains(d.Secrets, name) {
			return out, domain.ErrInvalid.WithMessage(i18n.T("Tajný údaj nepatří k žádné vyjmenované proměnné."))
		}
	}
	for _, name := range d.Secrets {
		value := in.Secrets[name]
		if value == "" {
			value = old.Env[name]
		}
		if value == "" || len(value) > 16<<10 || strings.ContainsAny(value, "\r\n\x00") {
			return out, domain.ErrInvalid.WithMessage(i18n.T("Zadejte hodnotu proměnné ") + name + ".")
		}
		out.Env[name] = value
	}
	if out.BridgeKey == "" {
		out.BridgeKey, out.ProxyKey = randomKey(), randomKey()
	}
	out.InstallKey = randomKey()
	return out, nil
}

func (s *Service) sealSecrets(v apps.Secrets, serverID string) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return s.seal(secret{Value: string(raw)}, "app", serverID)
}

func (s *Service) openSecrets(sealed []byte, serverID string) (apps.Secrets, error) {
	var out apps.Secrets
	v, err := s.open(sealed, "app", serverID)
	if err == nil {
		err = json.Unmarshal([]byte(v.Value), &out)
	}
	return out, err
}

// The bridge of an app is opened with a key; an app serving HTTP itself is
// alone on its network with the gateway.
func appAuth(d apps.Definition) string {
	if d.Kind == apps.KindHTTP {
		return gwapi.AuthNone
	}
	return gwapi.AuthBearer
}

// AddApp records a new local app. The helper installs it.
func (s *Service) AddApp(ctx context.Context, actor *domain.Identity, in AppInput) (string, error) {
	if err := s.appOwner(actor); err != nil {
		return "", err
	}
	secrets, err := appSecrets(in, apps.Secrets{})
	if err != nil {
		return "", err
	}
	d, id := in.Definition, newID()
	sealed, err := s.sealSecrets(secrets, id)
	if err != nil {
		return "", err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One addition at a time, for the limit.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mcp-apps',0))`); err != nil {
			return err
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM mcp_apps WHERE state<>'removed'`).Scan(&count); err != nil {
			return err
		}
		if count >= apps.MaxApps {
			return domain.ErrStateConflict.WithMessage(fmt.Sprintf(i18n.T("Hub spouští nejvýš %d místních aplikací. Některou nejdřív odeberte."), apps.MaxApps))
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mcp_servers(id,slug,name,kind,url,allow_private,auth_kind,account_mode)
			VALUES($1,$2,$3,'app',$4,true,$5,'household')`, id, d.Slug, d.Name, d.URL(), appAuth(d)); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO mcp_apps(server_id,definition,sealed) VALUES($1,$2,$3)`, id, d, sealed); err != nil {
			return err
		}
		return s.storeBridgeKey(ctx, tx, id, d, secrets.BridgeKey)
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return "", domain.ErrStateConflict.WithMessage(i18n.T("Server s touto zkratkou už existuje."))
	}
	if err != nil {
		return "", err
	}
	s.audit(ctx, actor, "mcp.server.add", "mcp_server", id, nil)
	return id, s.writeApps(ctx, "")
}

func (s *Service) storeBridgeKey(ctx context.Context, tx pgx.Tx, serverID string, d apps.Definition, key string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM mcp_accounts WHERE server_id=$1`, serverID); err != nil {
		return err
	}
	if appAuth(d) == gwapi.AuthNone {
		return nil
	}
	account := newID()
	sealed, err := s.seal(secret{Value: key}, "account", account, serverID, "")
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO mcp_accounts(id,server_id,auth_kind,sealed) VALUES($1,$2,'bearer',$3)`, account, serverID, sealed)
	return err
}

type appRow struct {
	App
	sealed     []byte
	removeData bool
	enabled    bool // the server is not blocked
}

func (s *Service) appRows(ctx context.Context) ([]appRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.server_id::text, a.definition, a.state, a.revision, a.sealed, a.remove_data, s.enabled
		FROM mcp_apps a JOIN mcp_servers s ON s.id = a.server_id ORDER BY a.definition->>'name'`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a appRow, err error) {
		err = r.Scan(&a.ServerID, &a.Definition, &a.Wanted, &a.Revision, &a.sealed, &a.removeData, &a.enabled)
		return a, err
	})
}

// Apps lists the local apps with what the helper reported.
func (s *Service) Apps(ctx context.Context, actor *domain.Identity) ([]App, error) {
	if err := s.appOwner(actor); err != nil {
		return nil, err
	}
	rows, err := s.appRows(ctx)
	if err != nil {
		return nil, err
	}
	statuses := s.statuses(ctx)
	out := make([]App, len(rows))
	for i, r := range rows {
		r.Status = statuses[r.ServerID]
		_, err := s.openSecrets(r.sealed, r.ServerID)
		r.SecretsLost = err != nil && r.Wanted != apps.StateRemoved
		out[i] = r.App
	}
	return out, nil
}

// statuses is what the helper reported. A report that cannot be read is no
// report: it must not stop the owner from stopping an app.
func (s *Service) statuses(ctx context.Context) map[string]apps.Status {
	statuses, err := s.cfg.AppDir.Statuses()
	if err != nil {
		slog.WarnContext(ctx, "the report of the apps cannot be read", "err", err)
	}
	return statuses
}

// UpdateApp changes the definition or secrets: a new install. The same input
// again retries a failed one.
func (s *Service) UpdateApp(ctx context.Context, actor *domain.Identity, serverID string, in AppInput) error {
	if err := s.appOwner(actor); err != nil {
		return err
	}
	if err := uuid(serverID); err != nil {
		return err
	}
	d := in.Definition
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		var slug, kind string
		var sealed []byte
		if err := tx.QueryRow(ctx, `SELECT definition->>'slug', definition->>'kind', sealed FROM mcp_apps WHERE server_id=$1 AND state<>'removed'
			FOR UPDATE`, serverID).Scan(&slug, &kind, &sealed); err != nil {
			return notFound(err)
		}
		if slug != d.Slug {
			return domain.ErrInvalid.WithMessage(i18n.T("Zkratku aplikace změnit nejde."))
		}
		// Behind the bridge or answering HTTP itself: the running container of
		// the one would be taken for the other (see target).
		if (kind == apps.KindHTTP) != (d.Kind == apps.KindHTTP) {
			return domain.ErrInvalid.WithMessage(i18n.T("Způsob spojení nejde změnit, přidejte aplikaci znovu."))
		}
		old, err := s.openSecrets(sealed, serverID)
		if err != nil {
			// Sealed with another key: nothing of it is kept.
			slog.WarnContext(ctx, "app secrets cannot be opened", "server_id", serverID, "err", err)
			old = apps.Secrets{}
		}
		secrets, err := appSecrets(in, old)
		if err != nil {
			return err
		}
		if sealed, err = s.sealSecrets(secrets, serverID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_apps SET definition=$2, sealed=$3, revision=revision+1 WHERE server_id=$1`,
			serverID, d, sealed); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mcp_servers SET name=$2, url=$3, auth_kind=$4 WHERE id=$1`,
			serverID, d.Name, d.URL(), appAuth(d)); err != nil {
			return err
		}
		return s.storeBridgeKey(ctx, tx, serverID, d, secrets.BridgeKey)
	})
	s.audit(ctx, actor, "mcp.server.update", "mcp_server", serverID, err)
	if err != nil {
		return err
	}
	return s.writeApps(ctx, "")
}

func (s *Service) setApp(ctx context.Context, actor *domain.Identity, op, serverID, state string, removeData bool) error {
	if err := s.appOwner(actor); err != nil {
		return err
	}
	if err := uuid(serverID); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE mcp_apps SET state=$2, remove_data=$3 WHERE server_id=$1 AND (state<>'removed' OR $2='removed')`,
			serverID, state, removeData)
		if err == nil && tag.RowsAffected() == 0 {
			return domain.ErrNotFound
		}
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE mcp_servers SET enabled=$2 WHERE id=$1`, serverID, state == apps.StateRunning)
		}
		return err
	})
	s.audit(ctx, actor, op, "mcp_server", serverID, err)
	if err != nil {
		return err
	}
	if state != apps.StateRunning {
		serverID = ""
	}
	return s.writeApps(ctx, serverID)
}

// SetAppRunning starts or stops an app.
func (s *Service) SetAppRunning(ctx context.Context, actor *domain.Identity, serverID string, running bool) error {
	state := apps.StateStopped
	if running {
		state = apps.StateRunning
	}
	return s.setApp(ctx, actor, "mcp.server.enabled", serverID, state, false)
}

// RemoveApp asks the helper to remove the app. Its data stay unless the owner
// asks otherwise. The server disappears once the helper has done it.
func (s *Service) RemoveApp(ctx context.Context, actor *domain.Identity, serverID string, removeData bool) error {
	return s.setApp(ctx, actor, "mcp.server.remove", serverID, apps.StateRemoved, removeData)
}

const anyApp = "*"

// writeApps writes the wanted state for the helper, and the secrets of the
// installs it has not done yet. An app whose secrets cannot be read fails the
// call only when it is needed (an id, or anyApp): otherwise what was asked for
// is done and Apps tells which one it is.
func (s *Service) writeApps(ctx context.Context, needed string) error {
	s.apps.Lock()
	defer s.apps.Unlock()
	rows, err := s.appRows(ctx)
	if err != nil {
		return err
	}
	statuses := s.statuses(ctx)
	// What the helper was told last; nothing when there is no such file.
	previous := map[string]apps.Wanted{}
	if last, err := s.cfg.AppDir.Request(); err == nil {
		for _, w := range last.Apps {
			previous[w.ID] = w
		}
	}
	var unread error
	var req apps.Request
	for _, r := range rows {
		state := r.Wanted
		if state == apps.StateRunning && !r.enabled {
			state = apps.StateStopped
		}
		req.Apps = append(req.Apps, apps.Wanted{ID: r.ServerID, Definition: r.Definition, Revision: r.Revision,
			State: state, RemoveData: r.removeData})
		status, known := statuses[r.ServerID]
		if r.Wanted == apps.StateRemoved || known && status.Revision == r.Revision {
			if err := s.cfg.AppDir.RemoveSecrets(r.ServerID); err != nil {
				return err
			}
			continue
		}
		secrets, err := s.openSecrets(r.sealed, r.ServerID)
		if err != nil {
			// The others, and above all a stop, still reach the helper. It
			// installs nothing without a handover file, so none may be left
			// over; an app left running is told what it was told before.
			slog.ErrorContext(ctx, "app secrets cannot be opened", "server_id", r.ServerID, "err", err)
			if needed == anyApp || needed == r.ServerID {
				unread = domain.ErrStateConflict.WithMessage(i18n.T("Uložené tajné údaje aplikace ") + r.Definition.Name +
					i18n.T(" nejde přečíst (změnil se klíč Hubu), proto se nenainstaluje ani nespustí."))
			}
			if err := s.cfg.AppDir.RemoveSecrets(r.ServerID); err != nil {
				return err
			}
			if was, ok := previous[r.ServerID]; ok && state == apps.StateRunning {
				req.Apps[len(req.Apps)-1] = was
			}
			continue
		}
		if err := s.cfg.AppDir.SaveSecrets(r.ServerID, secrets); err != nil {
			return err
		}
	}
	if err := s.cfg.AppDir.SaveRequest(req); err != nil {
		return err
	}
	return unread
}

// sweepApps forgets the apps the helper has removed and writes the wanted state
// again, so a lost file comes back.
func (s *Service) sweepApps(ctx context.Context) error {
	if s.cfg.AppDir == "" {
		return nil
	}
	rows, err := s.appRows(ctx)
	if err != nil {
		return err
	}
	statuses := s.statuses(ctx)
	var removed []string
	for _, r := range rows {
		if r.Wanted == apps.StateRemoved && statuses[r.ServerID].State == apps.StateRemoved {
			removed = append(removed, r.ServerID)
		}
	}
	if len(removed) > 0 {
		if _, err := s.pool.Exec(ctx, `DELETE FROM mcp_servers WHERE id=ANY($1::uuid[])`, removed); err != nil {
			return err
		}
	}
	return s.writeApps(ctx, anyApp)
}
