package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"familyhub/internal/config"
	"familyhub/internal/db"
	"familyhub/internal/i18n"
	"familyhub/internal/tasks"

	"github.com/jackc/pgx/v5"
)

func init() {
	commands["version"] = command{i18n.T("vypíše verzi"), func(context.Context, []string) error {
		fmt.Println(Version)
		return nil
	}}
	commands["migrate"] = command{i18n.T("provede migrace databáze (vlastník schématu)"), runMigrate}
}

func runMigrate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	target := fs.Int("to", 0, i18n.T("cílová verze schématu, 0 = nejnovější"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	var l config.Loader
	url := db.WithPassword(l.Required("HUB_OWNER_DATABASE_URL"), l.String("HUB_OWNER_DB_PASSWORD", ""))
	role := l.String("HUB_APP_DB_ROLE", "hub_app")
	password := l.Required("HUB_APP_DB_PASSWORD")
	if err := l.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf(i18n.T("databáze nedostupná: %w"), err)
	}
	defer conn.Close(ctx)
	if err := ensureAppRole(ctx, conn, role, password); err != nil {
		return err
	}
	applied, err := db.Migrate(ctx, conn, *target, role)
	if err != nil {
		return err
	}
	// The company realm registers its own worker here, so that start, update and
	// restore need no separate step. Only for the current schema.
	if path := os.Getenv("HUB_WORK_NODE_TOKEN_PATH"); path != "" && *target == 0 && liveDatabase(url) {
		if err := ensureWorkNode(ctx, url, path); err != nil {
			return fmt.Errorf(i18n.T("registrace firemního uzlu: %w"), err)
		}
	}
	fmt.Printf(i18n.T("Migrace hotova, nově provedeno: %d %v\n"), len(applied), applied)
	return nil
}

// liveDatabase tells the installation's database from the ones a restore
// prepares beside it: the live one is always called "hub".
func liveDatabase(url string) bool {
	cfg, err := pgx.ParseConfig(url)
	return err == nil && cfg.Database == "hub"
}

// ensureWorkNode reads the token from a file; without one there is nothing to
// register yet.
func ensureWorkNode(ctx context.Context, url, path string) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, url, 1)
	if err != nil {
		return err
	}
	defer pool.Close()
	return tasks.New(tasks.Config{Pool: pool, WorkRealm: true}).EnsureWorkNode(ctx, strings.TrimSpace(string(raw)))
}

// ensureAppRole creates the restricted login used by the running services.
func ensureAppRole(ctx context.Context, conn *pgx.Conn, role, password string) error {
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)", role).Scan(&exists); err != nil {
		return err
	}
	verb := "CREATE"
	if exists {
		verb = "ALTER"
	}
	// DDL takes no parameters; format() quotes both values on the server.
	var stmt string
	if err := conn.QueryRow(ctx, "SELECT format($1 || ' ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE PASSWORD %L', $2::text, $3::text)",
		verb, role, password).Scan(&stmt); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, stmt); err != nil {
		return errors.New(i18n.T("nastavení databázové role selhalo"))
	}
	if err := takeBackAppRole(ctx, conn, role); err != nil {
		return fmt.Errorf(i18n.T("vrácení databázové role do výchozího stavu: %w"), err)
	}
	return nil
}

// takeBackAppRole undoes what the application role can write outside the data:
// its own settings (kept by the server, so no restore brings the old ones back),
// objects in the databases every new one is copied from or administered through,
// and a hold on the migration lock. The password is set again by the caller.
func takeBackAppRole(ctx context.Context, conn *pgx.Conn, role string) error {
	if err := execEach(ctx, conn, `
		SELECT format('ALTER ROLE %I RESET ALL', $1::text)
		UNION ALL
		SELECT format('ALTER ROLE %I IN DATABASE %I RESET ALL', $1::text, d.datname)
		  FROM pg_db_role_setting s JOIN pg_database d ON d.oid = s.setdatabase
		  JOIN pg_roles r ON r.oid = s.setrole WHERE r.rolname = $1`, role); err != nil {
		return err
	}
	// A session in template1 blocks CREATE DATABASE, and a large object there
	// is copied into every new database.
	if err := execEach(ctx, conn, `SELECT format('REVOKE CONNECT, TEMPORARY ON DATABASE %I FROM PUBLIC', datname)
		FROM pg_database WHERE datname IN ('template1', 'postgres')`); err != nil {
		return err
	}
	if _, err := conn.Exec(ctx, `SELECT pg_terminate_backend(a.pid, 5000) FROM pg_stat_activity a
		WHERE a.usename = $1 AND a.pid <> pg_backend_pid() AND (a.datname IN ('template1', 'postgres')
		   OR EXISTS (SELECT 1 FROM pg_locks l WHERE l.pid = a.pid AND l.locktype = 'advisory'
		     AND l.objsubid = 1 AND (l.classid::bigint << 32) + l.objid::bigint = $2))`,
		role, int64(db.MigrateLock)); err != nil {
		return err
	}
	rows, err := conn.Query(ctx, `SELECT DISTINCT d.datname::text FROM pg_shdepend s
		JOIN pg_database d ON d.oid = s.dbid JOIN pg_roles r ON r.oid = s.refobjid
		WHERE s.refclassid = 'pg_authid'::regclass AND r.rolname = $1
		  AND d.datname IN ('template1', 'postgres') AND d.datname <> current_database()`, role)
	if err != nil {
		return err
	}
	elsewhere, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range elsewhere {
		if err := dropOwned(ctx, conn.Config(), name, role); err != nil {
			return fmt.Errorf(i18n.T("databáze %s: %w"), name, err)
		}
	}
	// The application has no large objects of its own.
	return unlinkOwned(ctx, conn, role)
}

// unlinkOwned removes large objects of the role in batches: each one takes a
// lock until the end of its transaction, and the server has room for only some
// thousands. After a minute it leaves the rest to the next start, because they
// do no harm in the database and must not keep the Hub from starting.
func unlinkOwned(ctx context.Context, conn *pgx.Conn, role string) error {
	for end := time.Now().Add(time.Minute); time.Now().Before(end); {
		tag, err := conn.Exec(ctx, `SELECT lo_unlink(oid) FROM (SELECT o.oid FROM pg_largeobject_metadata o
			JOIN pg_roles r ON r.oid = o.lomowner WHERE r.rolname = $1 LIMIT 1000) batch`, role)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
	}
	return nil
}

func dropOwned(ctx context.Context, cfg *pgx.ConnConfig, database, role string) error {
	cfg.Database = database
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	if err := unlinkOwned(ctx, conn, role); err != nil {
		return err
	}
	_, err = conn.Exec(ctx, "DROP OWNED BY "+pgx.Identifier{role}.Sanitize())
	return err
}

// execEach runs the statements a query returns.
func execEach(ctx context.Context, conn *pgx.Conn, query string, args ...any) error {
	rows, err := conn.Query(ctx, query, args...)
	if err != nil {
		return err
	}
	statements, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, s := range statements {
		if _, err := conn.Exec(ctx, s); err != nil {
			return err
		}
	}
	return nil
}
