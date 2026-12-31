package db_test

import (
	"context"
	"testing"

	"familyhub/internal/db"
	"familyhub/internal/db/dbtest"
)

// Migrate fills the words of rows that exist already or were written by an
// older binary.
func TestMigrateFillsWords(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO spaces(kind,slug,name) VALUES('family','family','family')`)
	exec(`INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','a','A')`)
	exec(`INSERT INTO memories(space_id,author_id,text) SELECT s.id, p.id, 'Výlet číslo ' || i
		FROM spaces s, principals p, generate_series(1,1203) i`)
	exec(`INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,idempotency_key,request_hash,deadline)
		SELECT s.id, p.id, 'demo', 'q', 'q', 'Zalít muškáty', 'k', ''::bytea, now() FROM spaces s, principals p`)
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	if _, err := db.Migrate(ctx, c.Conn(), 0, ""); err != nil {
		t.Fatal(err)
	}
	var missing, filled int
	var task string
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE words IS NULL),
		count(*) FILTER (WHERE words LIKE '%cislo vylet'), (SELECT words FROM tasks) FROM memories`).
		Scan(&missing, &filled, &task); err != nil {
		t.Fatal(err)
	}
	if missing != 0 || filled != 1203 || task != "muskaty zalit" {
		t.Fatalf("missing %d, filled %d, task %q", missing, filled, task)
	}
}
