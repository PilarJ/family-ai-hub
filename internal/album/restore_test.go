package album_test

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os/exec"
	"path/filepath"
	"testing"

	"familyhub/internal/album"
	"familyhub/internal/backup"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Photographs live in the database, so a restored backup must give them back
// with the same key of files.
func TestRestoredPhotographsAreReadable(t *testing.T) {
	if _, err := exec.LookPath("pg_dump"); err != nil {
		t.Skip("pg_dump is not available")
	}
	w := famtest.New(t, catalog)
	pic := gps(t)
	m := moment(w, "adam", args{"title": "Výlet", "date": "2020-07-14"})
	fileID := addPhoto(w, "adam", m.ID, pic)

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
	name := "t_album_" + hex.EncodeToString(b)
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
	got, err := open(w, "adam", fileID, false)
	w.Must(err)
	if !bytes.Equal(got, pic) {
		t.Error("the restored photograph differs")
	}
	if r := famtest.Do[album.Moment](w, "adam", "moment_get", args{"id": m.ID}); r.Photos != 1 || r.Title != "Výlet" {
		t.Errorf("%+v", r)
	}
}
