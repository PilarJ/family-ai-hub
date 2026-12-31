package main

import (
	"os/exec"
	"testing"

	"familyhub/internal/db/dbtest"
)

// The query of scripts/live.sh that accepts the step of the external client,
// run as it is against the real schema: only the one time value sent over an
// OAuth connection of that account through the public address counts.
func TestLiveExternalEvidence(t *testing.T) {
	pool := dbtest.New(t)
	exec_ := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec_(`INSERT INTO principals(id,kind,profile,name,display_name) VALUES
		('11111111-1111-4111-8111-111111111111','human','adult','jana','Jana'),
		('11111111-1111-4111-8111-222222222222','human','adult','petr','Petr')`)
	exec_(`INSERT INTO spaces(id,kind,slug,name) VALUES ('22222222-2222-4222-8222-222222222222','family','family','Rodina')`)
	// send stores a memory the way a call over the given connection is audited.
	send := func(text, account, kind, audience, client string) {
		t.Helper()
		exec_(`WITH p AS (SELECT id FROM principals WHERE name=$2),
			c AS (INSERT INTO connections(principal_id,kind,client_name,audience) SELECT id,$3,$5,$4 FROM p RETURNING id, principal_id),
			m AS (INSERT INTO memories(space_id,author_id,text) SELECT '22222222-2222-4222-8222-222222222222',principal_id,$1 FROM c RETURNING id)
			INSERT INTO audit(principal_id,connection_id,operation,object_type,object_id,outcome)
			SELECT c.principal_id,c.id,'memory.save','memory',m.id::text,'ok' FROM c, m`, text, account, kind, audience, client)
	}
	send("externi-local", "jana", "oauth", "private", "Claude")
	send("externi-token", "jana", "pat", "public", "Claude")
	send("externi-guide", "jana", "oauth", "public", "hubtest-abc123")
	send("externi-other", "petr", "oauth", "public", "Claude")
	send("Ulož externi-good prosím", "jana", "oauth", "public", "Claude")
	for nonce, want := range map[string]string{
		"externi-local": "", "externi-token": "", "externi-guide": "", "externi-other": "", "externi-never": "",
		"externi-good": "Claude",
	} {
		query, err := exec.Command("/bin/bash", "-c",
			`eval "$(sed -n '/^external_sql() {/,/^}/p' ../../scripts/live.sh)"; external_sql "$1" jana`, "bash", nonce).Output()
		if err != nil || len(query) == 0 {
			t.Fatalf("external_sql: %q %v", query, err)
		}
		var got string
		if err := pool.QueryRow(t.Context(), "SELECT coalesce(("+string(query)+"),'')").Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("%s: %q, want %q", nonce, got, want)
		}
	}
}
