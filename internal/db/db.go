// Package db owns the connection pool and versioned SQL migrations.
package db

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"familyhub/internal/i18n"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// MigrateLock is the advisory lock a migration holds.
const MigrateLock = 7224190001

// Open creates a bounded pool and verifies connectivity.
func Open(ctx context.Context, url string, maxConns int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New(i18n.T("neplatná adresa databáze")) // the original error may contain the password
	}
	cfg.MaxConns = int32(maxConns)
	cfg.MaxConnIdleTime = 5 * time.Minute
	cfg.ConnConfig.ConnectTimeout = 5 * time.Second
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("databáze: %w"), err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf(i18n.T("databáze nedostupná: %w"), err)
	}
	return pool, nil
}

type Migration struct {
	Version int
	Name    string
	SQL     string
	Sum     string
	// MinCompatible is the oldest schema version whose binaries still work on
	// the result. Header: "-- min-compatible: N". Default: the version itself,
	// i.e. the migration is not backward compatible.
	MinCompatible int
}

var minCompatible = regexp.MustCompile(`(?m)^-- min-compatible: (\d+)$`)

func Migrations() ([]Migration, error) { return loadMigrations(migrationFS) }

func loadMigrations(src fs.FS) ([]Migration, error) {
	files, err := fs.Glob(src, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	var out []Migration
	for i, f := range files {
		raw, err := fs.ReadFile(src, f)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(strings.TrimPrefix(f, "migrations/"), ".sql")
		num, _, _ := strings.Cut(name, "_")
		v, err := strconv.Atoi(num)
		if err != nil || v != i+1 {
			return nil, fmt.Errorf(i18n.T("migrace %s: číslování musí být souvislé"), name)
		}
		m := Migration{Version: v, Name: name, SQL: string(raw), MinCompatible: v}
		if g := minCompatible.FindStringSubmatch(m.SQL); g != nil {
			m.MinCompatible, _ = strconv.Atoi(g[1])
		}
		sum := sha256.Sum256(raw)
		m.Sum = hex.EncodeToString(sum[:])
		out = append(out, m)
	}
	return out, nil
}

// Migrate applies pending migrations up to target (0 = all), each in its own
// transaction, under an advisory lock. appRole, if set, gets DML rights only.
func Migrate(ctx context.Context, conn *pgx.Conn, target int, appRole string) (applied []string, err error) {
	all, err := Migrations()
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", MigrateLock); err != nil {
		return nil, err
	}
	defer conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", MigrateLock)
	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY, name text NOT NULL, checksum text NOT NULL,
		min_compatible int NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, err
	}
	for _, m := range all {
		if target > 0 && m.Version > target {
			break
		}
		var sum string
		err := conn.QueryRow(ctx, "SELECT checksum FROM schema_migrations WHERE version=$1", m.Version).Scan(&sum)
		if err == nil {
			if sum != m.Sum {
				return applied, fmt.Errorf(i18n.T("migrace %s se liší od už provedené verze"), m.Name)
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return applied, err
		}
		if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, m.SQL); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO schema_migrations(version,name,checksum,min_compatible)
				VALUES($1,$2,$3,$4)`, m.Version, m.Name, m.Sum, m.MinCompatible)
			return err
		}); err != nil {
			return applied, fmt.Errorf(i18n.T("migrace %s: %w"), m.Name, err)
		}
		applied = append(applied, m.Name)
	}
	if target == 0 || target >= wordsVersion {
		if err := fillWords(ctx, conn); err != nil {
			return applied, fmt.Errorf(i18n.T("doplnění slov pro hledání: %w"), err)
		}
	}
	if appRole != "" {
		if err := grant(ctx, conn, appRole); err != nil {
			return applied, err
		}
	}
	return applied, nil
}

func grant(ctx context.Context, conn *pgx.Conn, role string) error {
	r := pgx.Identifier{role}.Sanitize()
	for _, q := range []string{
		"GRANT USAGE ON SCHEMA public TO " + r,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO " + r,
		"GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO " + r,
		"REVOKE UPDATE, DELETE ON audit FROM " + r,
		"REVOKE INSERT, UPDATE, DELETE ON schema_migrations FROM " + r,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			return fmt.Errorf(i18n.T("oprávnění role: %w"), err)
		}
	}
	return nil
}

// CheckSchema verifies that this binary can run on the current schema. Older
// binaries are accepted on a newer schema when every newer migration says so.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool) error {
	all, err := Migrations()
	if err != nil {
		return err
	}
	mine := all[len(all)-1].Version
	var have, minCompat int
	if err := pool.QueryRow(ctx, `SELECT coalesce(max(version),0), coalesce(max(min_compatible),0)
		FROM schema_migrations`).Scan(&have, &minCompat); err != nil {
		return fmt.Errorf(i18n.T("schéma databáze nelze ověřit: %w"), err)
	}
	if have < mine {
		return fmt.Errorf(i18n.T("schéma databáze je ve verzi %d, aplikace potřebuje %d: spusťte migraci"), have, mine)
	}
	if minCompat > mine {
		return fmt.Errorf(i18n.T("schéma databáze vyžaduje novější aplikaci (nejméně schéma %d, tato má %d)"), minCompat, mine)
	}
	return nil
}

// WithPassword adds a password kept in a separate secret file to a database URL.
func WithPassword(rawURL, password string) string {
	u, err := url.Parse(rawURL)
	if err != nil || password == "" || u.User == nil {
		return rawURL
	}
	u.User = url.UserPassword(u.User.Username(), password)
	return u.String()
}

// LockWithdrawals is the first statement of a transaction that takes a right
// away: a member, a connection, a server, an account or a permission. Waiting
// orders are then cancelled under the lock (migration 0009), and a transaction
// that took rows before it could deadlock with another one. Single statements
// are covered by triggers.
//
// It first waits for the requests elsewhere that are under way (TryHoldSending),
// so that none of them is confirmed to be possible any more once this commits.
// Only withdrawals and those requests wait for each other: who sends never
// waits for this lock, and everything else never asks for it.
func LockWithdrawals(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('rights.sending',0))`); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mcp-withdraw',0))`)
	return err
}

// TryHoldSending is taken by a transaction that sends a request which changes
// something elsewhere, before it looks at the rights, and is kept until the
// answer is in. False: a withdrawal is waiting or under way, send later.
func TryHoldSending(ctx context.Context, tx pgx.Tx) (held bool, err error) {
	err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock_shared(hashtextextended('rights.sending',0))`).Scan(&held)
	return held, err
}

// HoldRights is the first statement of a transaction that acts on somebody's
// rights: they cannot be taken away before it ends. Such changes run together.
func HoldRights(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('mcp-withdraw',0))`)
	return err
}
