package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"familyhub/internal/i18n"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// lockWait is how long a backup waits for a table somebody else has locked.
var lockWait = time.Minute

// connect fixes the session settings that influence the text form of rows.
func connect(ctx context.Context, databaseURL string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New(i18n.T("neplatná adresa databáze")) // the original error may contain the password
	}
	cfg.RuntimeParams["timezone"] = "UTC"
	cfg.RuntimeParams["datestyle"] = "ISO, YMD"
	cfg.RuntimeParams["idle_in_transaction_session_timeout"] = "0"
	cfg.ConnectTimeout = 10 * time.Second
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("databáze nedostupná: %w"), err)
	}
	return conn, nil
}

// pgTool prepares pg_dump or pg_restore. The password goes through a private
// PGPASSFILE so that it never appears in the process list.
func pgTool(ctx context.Context, env, name, databaseURL, workDir string, args ...string) (*exec.Cmd, error) {
	u, err := url.Parse(databaseURL)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, errors.New(i18n.T("adresa databáze musí mít tvar postgres://"))
	}
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New(i18n.T("neplatná adresa databáze"))
	}
	if u.User != nil {
		u.User = url.User(u.User.Username())
	}
	q := u.Query()
	q.Del("password")
	u.RawQuery = q.Encode()

	if bin := os.Getenv(env); bin != "" {
		name = bin
	}
	cmd := exec.CommandContext(ctx, name, append(args, "--no-password", "--dbname="+u.String())...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "PGPASSWORD=") && !strings.HasPrefix(e, "PGPASSFILE=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	if cfg.Password != "" {
		pass := filepath.Join(workDir, "pgpass")
		escaped := strings.NewReplacer(`\`, `\\`, ":", `\:`).Replace(cfg.Password)
		if err := os.WriteFile(pass, []byte("*:*:*:*:"+escaped+"\n"), 0o600); err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "PGPASSFILE="+pass)
	}
	return cmd, nil
}

// dumpDatabase takes the counts, digests and dump from one exported snapshot,
// so they agree even while the hub keeps writing.
func dumpDatabase(ctx context.Context, databaseURL, workDir, out string) (*Manifest, error) {
	conn, err := connect(ctx, databaseURL)
	if err != nil {
		return nil, err
	}
	defer conn.Close(context.WithoutCancel(ctx))
	wait := strconv.FormatInt(lockWait.Milliseconds(), 10)
	if _, err := conn.Exec(ctx, `SELECT set_config('lock_timeout', $1, false)`, wait); err != nil {
		return nil, fmt.Errorf(i18n.T("databáze není připravená k záloze: %w"), err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO settings(key,value) VALUES('installation_id', to_jsonb(gen_random_uuid()::text))
		ON CONFLICT (key) DO NOTHING`); err != nil {
		return nil, fmt.Errorf(i18n.T("databáze není připravená k záloze: %w"), err)
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	m := &Manifest{FormatVersion: formatVersion, CreatedAt: time.Now().UTC().Truncate(time.Second)}
	var snapshot string
	if err := tx.QueryRow(ctx, `SELECT pg_export_snapshot(),
		(SELECT coalesce(max(version),0) FROM schema_migrations),
		coalesce((SELECT left(value #>> '{}', 64) FROM settings WHERE key='installation_id'), '')`).Scan(&snapshot, &m.SchemaVersion, &m.InstallationID); err != nil {
		return nil, fmt.Errorf(i18n.T("databáze není připravená k záloze: %w"), err)
	}
	// The application can write this row: anything but an ID counts as none.
	if !uuidPattern.MatchString(m.InstallationID) {
		m.InstallationID = ""
	}
	if m.Tables, m.Digests, err = inventory(ctx, tx); err != nil {
		return nil, fmt.Errorf(i18n.T("data nelze spočítat: %w"), err)
	}
	m.ExtraDigests = map[string]string{}
	for _, name := range extraDigested {
		if sum, ok := m.Digests[name]; ok {
			m.ExtraDigests[name] = sum
			delete(m.Digests, name)
		}
	}

	cmd, err := pgTool(ctx, "HUB_PG_DUMP", "pg_dump", databaseURL, workDir, "--format=custom", "--snapshot="+snapshot, "--lock-wait-timeout="+wait)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = f, &stderr
	if err := cmd.Run(); err != nil {
		first, _, _ := strings.Cut(stderr.String(), "\n")
		return nil, fmt.Errorf(i18n.T("pg_dump selhal: %w %s"), err, first)
	}
	return m, f.Close()
}

func restoreDump(ctx context.Context, databaseURL, workDir, dump string) error {
	cmd, err := pgTool(ctx, "HUB_PG_RESTORE", "pg_restore", databaseURL, workDir,
		"--no-owner", "--no-privileges", "--single-transaction", "--exit-on-error")
	if err != nil {
		return err
	}
	f, err := os.Open(dump)
	if err != nil {
		return err
	}
	defer f.Close()
	cmd.Stdin = f
	// stderr is dropped: pg_restore errors can quote row contents.
	if err := cmd.Run(); err != nil {
		return fmt.Errorf(i18n.T("pg_restore selhal (%w); cílová databáze zůstala beze změny"), err)
	}
	return nil
}
