package docs_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os/exec"
	"path/filepath"
	"testing"

	"familyhub/internal/backup"
	"familyhub/internal/docs"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Scans live in the database, so a restored backup must give them back with the
// same key of files.
func TestRestoredScanIsReadable(t *testing.T) {
	if _, err := exec.LookPath("pg_dump"); err != nil {
		t.Skip("pg_dump is not available")
	}
	w := famtest.New(t, catalog)
	d := pass(w, nil)
	scan := []byte("%PDF-1.4 vymyšlený sken")
	fileID := addFile(w, "adam", docs.Kind, d.ID, scan)

	dir := t.TempDir()
	key, file := filepath.Join(dir, "key"), filepath.Join(dir, "hub.age")
	recipient, err := backup.Keygen(key)
	w.Must(err)
	source := w.Pool.Config().ConnString()
	_, err = backup.Create(ctx, backup.CreateOptions{DatabaseURL: source, Recipient: recipient, Out: file, AppVersion: "test"})
	w.Must(err)

	admin, err := pgx.Connect(ctx, source)
	w.Must(err)
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_docs_" + hex.EncodeToString(b)
	_, err = admin.Exec(ctx, "CREATE DATABASE "+name)
	w.Must(err)
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	u, err := url.Parse(source)
	w.Must(err)
	u.Path = "/" + name
	_, err = backup.Restore(ctx, backup.RestoreOptions{Identity: key, In: file, DatabaseURL: u.String()})
	w.Must(err)

	pool, err := pgxpool.New(ctx, u.String())
	w.Must(err)
	t.Cleanup(pool.Close)
	env := *w.Runner.Env
	env.Pool = pool
	w.Runner = ops.NewRunner(&env, catalog)
	got, err := open(w, "adam", fileID)
	w.Must(err)
	if !bytes.Equal(got, scan) {
		t.Error("the restored scan differs")
	}
	if r := famtest.Do[docs.Document](w, "adam", "doc_get", args{"id": d.ID}); r.Files != 1 || r.Title != "Cestovní pas" {
		t.Errorf("%+v", r)
	}
}
