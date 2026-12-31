package db_test

import (
	"context"
	"testing"

	"familyhub/internal/db"
	"familyhub/internal/db/dbtest"
)

func TestMigrateIsRepeatable(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	if err := db.CheckSchema(ctx, pool); err != nil {
		t.Fatal(err)
	}
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	applied, err := db.Migrate(ctx, c.Conn(), 0, "")
	if err != nil || len(applied) != 0 {
		t.Fatalf("second run applied %v, err %v", applied, err)
	}
}

func TestCheckSchemaRejectsIncompatibleNewerSchema(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	insert := `INSERT INTO schema_migrations(version,name,checksum,min_compatible) VALUES($1,'x','x',$2)`
	if _, err := pool.Exec(ctx, insert, 900, 1); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckSchema(ctx, pool); err != nil {
		t.Fatalf("compatible newer schema rejected: %v", err)
	}
	if _, err := pool.Exec(ctx, insert, 901, 901); err != nil {
		t.Fatal(err)
	}
	if err := db.CheckSchema(ctx, pool); err == nil {
		t.Fatal("incompatible newer schema accepted")
	}
}
