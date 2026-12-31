package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The application role can alter its own settings, leave objects in other
// databases and hold locks. None of it may reach past a migration.
func TestMigrateTakesBackWhatTheRoleCanWrite(t *testing.T) {
	base := os.Getenv("HUB_TEST_DATABASE_URL")
	if base == "" {
		if os.Getenv("HUB_TEST_REQUIRE_DB") != "" {
			t.Fatal("HUB_TEST_DATABASE_URL is required")
		}
		t.Skip("HUB_TEST_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	role, database := "app_"+hex.EncodeToString(b), "r_"+hex.EncodeToString(b)

	at := func(name, user, password string) string {
		u, err := url.Parse(base)
		if err != nil {
			t.Fatal(err)
		}
		u.Path = "/" + name
		if user != "" {
			u.User = url.UserPassword(user, password)
		}
		return u.String()
	}
	connect := func(to string) *pgx.Conn {
		c, err := pgx.Connect(ctx, to)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close(context.Background()) })
		return c
	}
	run := func(c *pgx.Conn, q string) {
		t.Helper()
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	owner := connect(base)
	run(owner, "CREATE DATABASE "+database)
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = owner.Exec(bg, "DROP DATABASE IF EXISTS "+database+" WITH (FORCE)")
		if c, err := pgx.Connect(bg, at("postgres", "", "")); err == nil {
			_, _ = c.Exec(bg, "DROP OWNED BY "+role)
			_ = c.Close(bg)
		}
		_, _ = owner.Exec(bg, "DROP ROLE IF EXISTS "+role)
	})
	t.Setenv("HUB_OWNER_DATABASE_URL", at(database, "", ""))
	t.Setenv("HUB_APP_DB_ROLE", role)
	t.Setenv("HUB_APP_DB_PASSWORD", "first")
	t.Setenv("HUB_WORK_NODE_TOKEN_PATH", "")
	if err := runMigrate(ctx, nil); err != nil {
		t.Fatal(err)
	}

	// As on a server before this change.
	run(owner, "GRANT CONNECT ON DATABASE template1, postgres TO PUBLIC")
	// What a taken over application does.
	app := connect(at(database, role, "first"))
	run(app, "ALTER ROLE "+role+" SET default_transaction_read_only = on")
	run(app, "SET default_transaction_read_only = off")
	run(app, "ALTER ROLE "+role+" IN DATABASE "+database+" SET search_path = 'nowhere'")
	run(app, "ALTER ROLE "+role+" IN DATABASE postgres SET statement_timeout = 1")
	run(app, "ALTER ROLE "+role+" PASSWORD 'changed'")
	// More than this server can lock in one transaction, with its reserve.
	var many int
	if err := owner.QueryRow(ctx, `SELECT 3 * current_setting('max_locks_per_transaction')::int
		* current_setting('max_connections')::int`).Scan(&many); err != nil {
		t.Fatal(err)
	}
	run(app, fmt.Sprintf("SELECT count(lo_create(0)) FROM generate_series(1, %d)", many))
	// A large object in another database, and a session that holds the
	// migration lock. (The same path covers template1, which other tests of
	// this server need to stay unused.)
	elsewhere := connect(at("postgres", "", ""))
	run(elsewhere, "SET ROLE "+role)
	run(elsewhere, fmt.Sprintf("SELECT count(lo_create(0)) FROM generate_series(1, %d)", many))
	_ = elsewhere.Close(ctx)
	run(app, "SELECT pg_advisory_lock(7224190001)")

	if err := runMigrate(ctx, nil); err != nil {
		t.Fatalf("the next migration: %v", err)
	}
	count := func(c *pgx.Conn, q string, args ...any) (n int) {
		t.Helper()
		if err := c.QueryRow(ctx, q, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return n
	}
	if n := count(owner, "SELECT count(*) FROM pg_db_role_setting WHERE setrole = $1::text::regrole", role); n != 0 {
		t.Errorf("settings of the role left: %d", n)
	}
	if n := count(owner, `SELECT count(*) FROM pg_shdepend s JOIN pg_database d ON d.oid = s.dbid
		WHERE s.refclassid = 'pg_authid'::regclass AND s.refobjid = $1::text::regrole AND s.deptype = 'o'`, role); n != 0 {
		t.Errorf("objects owned by the role left: %d", n)
	}
	for _, name := range []string{"template1", "postgres"} {
		if count(owner, "SELECT has_database_privilege($1, $2, 'CONNECT')::int", role, name) != 0 {
			t.Errorf("the role may still connect to %s", name)
		}
	}
	// The password of the installation holds again.
	again := connect(at(database, role, "first"))
	run(again, "CREATE TEMP TABLE probe(i int)")
}
