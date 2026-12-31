package tasks

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const nodeTokenPrefix = "hubn_"

var (
	nameRe    = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	nodeKinds = []string{"simulator", "ha_bridge", "studio", "applier", "work"}
)

const nodeColumns = `id, name, kind, engine, queues, operations, projects, version, last_seen_at, revoked_at, problem,
	coalesce(revoked_at IS NULL AND problem='' AND last_seen_at > clock_timestamp() - make_interval(secs=>$1), false)`

func scanNode(row pgx.CollectableRow) (domain.Node, error) {
	var n domain.Node
	var ops []string
	err := row.Scan(&n.ID, &n.Name, &n.Kind, &n.Engine, &n.Queues, &ops, &n.Projects, &n.Version,
		&n.LastSeenAt, &n.RevokedAt, &n.Problem, &n.Online)
	for _, o := range ops {
		n.Operations = append(n.Operations, domain.Operation(o))
	}
	return n, err
}

var msgCloudOnly = i18n.T("Tento druh práce odchází do cloudu (ha_bridge, studio s frontou code), uzel musí mít engine cloud.")

// requiresCloud names the work whose content always leaves the home.
func requiresCloud(kind string, queues []string) bool {
	return kind == "ha_bridge" || kind == "studio" && slices.Contains(queues, "code")
}

// checkEngine refuses work when what the worker really does differs from the
// registration that cloud consent is decided by. The problem is stored for the
// administrator and audited when it changes, not on every poll.
func (s *Service) checkEngine(ctx context.Context, nodeID string, reported domain.Engine) error {
	var kind, stored string
	var engine domain.Engine
	var queues []string
	err := s.pool.QueryRow(ctx, `SELECT kind, engine, queues, problem FROM nodes WHERE id=$1 AND revoked_at IS NULL`,
		nodeID).Scan(&kind, &engine, &queues, &stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.ErrUnauthorized
	}
	if err != nil {
		return err
	}
	problem := ""
	switch {
	case requiresCloud(kind, queues) && engine != domain.EngineCloud:
		problem = msgCloudOnly + i18n.T(" Odvolejte uzel a založte ho znovu.")
	case reported != engine:
		said := i18n.T("žádný")
		if reported == domain.EngineLocal || reported == domain.EngineCloud {
			said = string(reported)
		}
		problem = i18n.T("Uzel je registrován s engine ") + string(engine) + i18n.T(", ale worker hlásí ") + said +
			i18n.T(". Opravte registraci nebo konfiguraci workeru.")
	}
	if problem != stored {
		if err := s.tx(ctx, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, `UPDATE nodes SET problem=$2 WHERE id=$1 AND problem<>$2`, nodeID, problem)
			if err != nil || problem == "" || tag.RowsAffected() == 0 {
				return err
			}
			return audit.WriteNode(ctx, tx, nodeID, "node.claim_rejected", "node", nodeID, domain.ErrForbidden.Code)
		}); err != nil {
			return err
		}
	}
	if problem != "" {
		return domain.ErrForbidden.WithMessage(problem)
	}
	return nil
}

func validList(list []string) bool {
	return !slices.ContainsFunc(list, func(s string) bool { return !validText(s, 100) || strings.TrimSpace(s) != s })
}

func (s *Service) CreateNode(ctx context.Context, n domain.Node) (domain.Node, string, error) {
	want := domain.OpPropose
	if n.Kind == "applier" {
		want = domain.OpApply
	}
	switch {
	case !nameRe.MatchString(n.Name):
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(i18n.T("Neplatný název uzlu."))
	case !slices.Contains(nodeKinds, n.Kind) || (n.Engine != domain.EngineLocal && n.Engine != domain.EngineCloud):
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(i18n.T("Neplatný druh nebo typ zpracování uzlu."))
	case len(n.Queues) == 0 || !validList(n.Queues) || !validList(n.Projects):
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(i18n.T("Neplatný seznam front nebo projektů."))
	// The company queue and its worker belong only to each other.
	case (n.Kind == "work" || slices.Contains(n.Queues, domain.QueueWork)) &&
		(n.Kind != "work" || !slices.Equal(n.Queues, []string{domain.QueueWork}) ||
			len(n.Projects) > 0 || n.Engine != domain.EngineLocal):
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(i18n.T("Uzel druhu work obsluhuje jen frontu work, místně a bez projektů; jiný uzel ji obsluhovat nesmí."))
	case requiresCloud(n.Kind, n.Queues) && n.Engine != domain.EngineCloud:
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(msgCloudOnly)
	case len(n.Operations) != 1 || n.Operations[0] != want:
		return domain.Node{}, "", domain.ErrInvalid.WithMessage(i18n.T("Applier smí jen nasazovat, ostatní uzly jen navrhovat."))
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails
	token := nodeTokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	hash := sha256.Sum256([]byte(token))
	projects := n.Projects
	if projects == nil {
		projects = []string{}
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO nodes(name,kind,engine,queues,operations,projects,token_hash)
			VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id`,
			n.Name, n.Kind, n.Engine, n.Queues, []string{string(want)}, projects, hash[:]).Scan(&n.ID)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return domain.ErrStateConflict.WithMessage(i18n.T("Uzel s tímto názvem už existuje."))
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "node.create", "node", n.ID, "ok")
	})
	if err != nil {
		return domain.Node{}, "", err
	}
	n.Projects, n.Version, n.LastSeenAt, n.RevokedAt, n.Online = projects, "", nil, nil, false
	return n, token, nil
}

func (s *Service) ListNodes(ctx context.Context) ([]domain.Node, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+nodeColumns+` FROM nodes ORDER BY name`, domain.NodeOfflineAfter.Seconds())
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, scanNode)
	if out == nil {
		out = []domain.Node{}
	}
	return out, err
}

// workNodeName is the node of the company queue that the installation itself
// keeps registered.
const workNodeName = "work-worker"

// EnsureWorkNode registers the company worker with the token the installation
// generated for it. A revoked node stays revoked as long as the token is the
// same; a new token (a reset credential, a restored database) replaces the old.
func (s *Service) EnsureWorkNode(ctx context.Context, token string) error {
	if !strings.HasPrefix(token, nodeTokenPrefix) || len(token) < len(nodeTokenPrefix)+32 {
		return domain.ErrInvalid.WithMessage(i18n.T("Neplatný token firemního uzlu."))
	}
	hash := sha256.Sum256([]byte(token))
	return s.tx(ctx, func(tx pgx.Tx) error {
		var nodeID string
		err := tx.QueryRow(ctx, `INSERT INTO nodes(name,kind,engine,queues,operations,token_hash)
			VALUES($1,'work','local',$2,$3,$4)
			ON CONFLICT (name) DO UPDATE SET token_hash=excluded.token_hash, revoked_at=NULL, problem=''
			WHERE nodes.kind='work' AND nodes.token_hash<>excluded.token_hash
			RETURNING id`, workNodeName, []string{domain.QueueWork}, []string{string(domain.OpPropose)}, hash[:]).Scan(&nodeID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, nil, "node.create", "node", nodeID, "ok")
	})
}

// RevokeNode cuts the credential and takes its leases away in one transaction.
func (s *Service) RevokeNode(ctx context.Context, name string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		var nodeID string
		var revoked bool
		err := tx.QueryRow(ctx, `SELECT id, revoked_at IS NOT NULL FROM nodes WHERE name=$1 FOR UPDATE`, name).
			Scan(&nodeID, &revoked)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil || revoked {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE nodes SET revoked_at=clock_timestamp() WHERE id=$1`, nodeID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id FROM tasks WHERE lease_node_id=$1 AND lease_id IS NOT NULL
			AND state IN ('running','validating','applying') ORDER BY id`, nodeID)
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range ids {
			t, err := lockTask(ctx, tx, id)
			if err != nil {
				return err
			}
			if t.LeaseNode != nodeID || t.LeaseID == "" {
				continue
			}
			switch t.State {
			case domain.StateRunning, domain.StateValidating:
				err = releaseLease(ctx, tx, t, i18n.T("pracovní uzel byl odvolán"))
			case domain.StateApplying:
				// The next applier must inspect the real state.
				if _, err = tx.Exec(ctx, `UPDATE tasks SET lease_id=NULL,
					lease_until=clock_timestamp()-interval '1 second' WHERE id=$1`, id); err == nil {
					err = note(ctx, tx, t, i18n.T("nasazující uzel byl odvolán"))
				}
			}
			if err != nil {
				return err
			}
		}
		return audit.Write(ctx, tx, nil, "node.revoke", "node", nodeID, "ok")
	})
}

func (s *Service) AuthenticateNode(ctx context.Context, token string) (*domain.Node, error) {
	if !strings.HasPrefix(token, nodeTokenPrefix) {
		return nil, domain.ErrUnauthorized
	}
	hash := sha256.Sum256([]byte(token))
	rows, err := s.pool.Query(ctx, `SELECT `+nodeColumns+` FROM nodes WHERE token_hash=$2 AND revoked_at IS NULL`,
		domain.NodeOfflineAfter.Seconds(), hash[:])
	if err != nil {
		return nil, err
	}
	n, err := pgx.CollectExactlyOneRow(rows, scanNode)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE nodes SET last_seen_at=clock_timestamp() WHERE id=$1
		AND (last_seen_at IS NULL OR last_seen_at < clock_timestamp() - make_interval(secs=>$2))`,
		n.ID, (10 * time.Second).Seconds()); err != nil {
		return nil, err
	}
	n.Online = true
	return &n, nil
}
