package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"familyhub/internal/core"
	"familyhub/internal/db/dbtest"
)

// Without stored files a restore needs no key; with one it cannot open it fails.
func TestFilesCheckCommand(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	t.Setenv("HUB_OWNER_DB_PASSWORD", "")
	args := []string{"check", "--key-file", filepath.Join(t.TempDir(), "missing"), "--database-url", pool.Config().ConnString()}
	if err := runFiles(ctx, args); err != nil {
		t.Fatalf("no files: %v", err)
	}
	for _, q := range []string{
		`INSERT INTO spaces(kind,slug,name) VALUES('private','private:adam','x')`,
		`INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','adam','Adam')`,
		`INSERT INTO objects(kind,module,space_id,author_id,title) SELECT 'todo','todo',s.id,p.id,'x' FROM spaces s, principals p`,
		`INSERT INTO files(object_id,meta,size,sha256,data,created_by) SELECT o.id,'\x00',1,'\x00','\x00',p.id FROM objects o, principals p`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if err := runFiles(ctx, args); err == nil {
		t.Fatal("files without a key passed")
	}
}

// Calendar sign-ins are sealed with the same key, also in a backup without files;
// a damaged preview is found too.
func TestFilesCheckSeesEverythingSealed(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	t.Setenv("HUB_OWNER_DB_PASSWORD", "")
	key := bytes.Repeat([]byte{3}, 32)
	keyFile := filepath.Join(t.TempDir(), "files_key")
	if err := os.WriteFile(keyFile, []byte(base64.StdEncoding.EncodeToString(key)), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"check", "--key-file", keyFile, "--database-url", pool.Config().ConnString()}
	exec := func(q string, a ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	seal := func(k []byte, bind string) []byte {
		t.Helper()
		sealed, err := core.Seal(k, []byte("x"), bind)
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	exec(`INSERT INTO spaces(kind,slug,name) VALUES('private','private:adam','x')`)
	exec(`INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','adam','Adam')`)
	const account = "00000000-0000-0000-0000-0000000000d1"
	exec(`INSERT INTO cal_accounts(id,owner_id,provider,name,secret,created_at) SELECT $1,id,'ics','a',$2,now() FROM principals`,
		account, seal(bytes.Repeat([]byte{4}, 32), "cal_account/"+account))
	if err := runFiles(ctx, args); err == nil {
		t.Fatal("a sign-in the key does not open passed")
	}
	exec(`UPDATE cal_accounts SET secret=$1`, seal(key, "cal_account/"+account))
	if err := runFiles(ctx, args); err != nil {
		t.Fatalf("the right key: %v", err)
	}
	const file = "00000000-0000-0000-0000-0000000000f1"
	exec(`INSERT INTO objects(kind,module,space_id,author_id,title) SELECT 'todo','todo',s.id,p.id,'x' FROM spaces s, principals p`)
	exec(`INSERT INTO files(id,object_id,meta,size,sha256,data,preview,created_by) SELECT $1,o.id,$2,1,'\x00',$3,$4,p.id FROM objects o, principals p`,
		file, seal(key, file+"/meta"), seal(key, file+"/data"), seal(key, file+"/preview"))
	if err := runFiles(ctx, args); err != nil {
		t.Fatalf("intact file: %v", err)
	}
	exec(`UPDATE files SET preview='\x0001'`)
	if err := runFiles(ctx, args); err == nil {
		t.Fatal("a damaged preview passed")
	}
}
