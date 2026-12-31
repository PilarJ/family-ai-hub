package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"familyhub/internal/db/dbtest"

	"filippo.io/age"
	"github.com/jackc/pgx/v5"
)

// pgTools picks pg_dump/pg_restore 18: an explicit override, the local client,
// or the one inside the development container.
func pgTools(t *testing.T) {
	t.Helper()
	if os.Getenv("HUB_PG_DUMP") != "" && os.Getenv("HUB_PG_RESTORE") != "" {
		return
	}
	if out, err := exec.Command("pg_dump", "--version").Output(); err == nil {
		f := strings.Fields(string(out))
		major, _, _ := strings.Cut(f[2], ".")
		if n, _ := strconv.Atoi(major); n >= 18 {
			return
		}
	}
	if exec.Command("docker", "exec", "familyhub-dev-pg", "true").Run() != nil {
		t.Skip("pg_dump 18 is not available")
	}
	// The wrapper runs the client inside the container: the published port
	// becomes 5432 and the password is passed through the environment.
	for env, tool := range map[string]string{"HUB_PG_DUMP": "pg_dump", "HUB_PG_RESTORE": "pg_restore"} {
		script := filepath.Join(t.TempDir(), tool)
		body := "#!/bin/sh\n" +
			"PGPASSWORD=$(sed 's/^\\*:\\*:\\*:\\*://' \"$PGPASSFILE\"); export PGPASSWORD\n" +
			"n=$#\nwhile [ $n -gt 0 ]; do a=$1; shift; n=$((n-1))\n" +
			"  case $a in --dbname=*) a=$(printf %s \"$a\" | sed -E 's/@[^/]+\\//@127.0.0.1:5432\\//');; esac\n" +
			"  set -- \"$@\" \"$a\"\ndone\n" +
			"exec docker exec -i -e PGPASSWORD familyhub-dev-pg " + tool + " \"$@\"\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(env, script)
	}
}

func emptyDB(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	base := os.Getenv("HUB_TEST_DATABASE_URL")
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "t_restore_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	return u.String()
}

const secretNote = "Tajný dárek je schovaný na půdě."

type fixture struct {
	source, key, recipient, file string
	exec                         func(sql string, args ...any)
}

func setup(t *testing.T) fixture {
	t.Helper()
	pool := dbtest.New(t)
	pgTools(t)
	exec := func(sql string, args ...any) {
		if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
			t.Error(err)
		}
	}
	exec(`INSERT INTO principals(kind,profile,name,display_name) VALUES('human','adult','adam','Adam')`)
	exec(`INSERT INTO local_credentials(principal_id,password_hash) SELECT id,'argon2-placeholder' FROM principals`)
	exec(`INSERT INTO spaces(kind,slug,name) VALUES('private','private:adam','x')`)
	exec(`INSERT INTO memories(space_id,author_id,text,search) SELECT s.id,p.id,$1,array_to_tsvector('{dark,pud}'::text[]) FROM spaces s, principals p`, secretNote)
	exec(`INSERT INTO attachments(memory_id,filename,content_type,size,sha256,data) SELECT id,'a.bin','application/octet-stream',4,'x','\x00ff10ab' FROM memories`)
	exec(`INSERT INTO audit(operation,outcome) VALUES('memory.save','ok')`)

	dir := t.TempDir()
	f := fixture{source: pool.Config().ConnString(), key: filepath.Join(dir, "key.txt"), file: filepath.Join(dir, "hub.age"), exec: exec}
	var err error
	if f.recipient, err = Keygen(f.key); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) create(t *testing.T, includes ...Include) *Manifest {
	t.Helper()
	m, err := Create(context.Background(), CreateOptions{DatabaseURL: f.source, Recipient: f.recipient,
		Out: f.file, AppVersion: "test", Includes: includes})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestKeygen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	recipient, err := Keygen(path)
	if err != nil || !strings.HasPrefix(recipient, "age1") || mode(t, path) != 0o600 {
		t.Fatal(recipient, err)
	}
	before, _ := os.ReadFile(path)
	if _, err := Keygen(path); err == nil {
		t.Fatal("an existing key must not be overwritten")
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("key changed")
	}
}

func TestRoundTripAndRefusals(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	conf := filepath.Join(t.TempDir(), "secret_key")
	if err := os.WriteFile(conf, []byte("hub-secret-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := f.create(t, Include{"secrets/secret_key", conf})
	if m.Tables["memories"] != 1 || m.Tables["attachments"] != 1 || m.InstallationID == "" || m.SchemaVersion < 1 ||
		len(m.Digests) != 2 || len(m.ExtraDigests) != 2 || len(m.Members) != 2 || mode(t, f.file) != 0o600 {
		t.Fatalf("manifest %+v", m)
	}
	raw, _ := os.ReadFile(f.file)
	for _, leak := range []string{secretNote, "hub-secret-value", "AGE-SECRET"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("plaintext %q in the backup", leak)
		}
	}
	got, err := Verify(f.key, f.file)
	if err != nil || got.InstallationID != m.InstallationID {
		t.Fatal(err)
	}

	target, out := emptyDB(t), t.TempDir()
	report, err := Restore(ctx, RestoreOptions{Identity: f.key, In: f.file, DatabaseURL: target, FilesOut: out})
	if err != nil || !report.CountsOK || !report.DigestsOK || report.Files != 1 || report.Tables["audit"] != 1 {
		t.Fatalf("restore %+v %v", report, err)
	}
	restored := filepath.Join(out, "secrets", "secret_key")
	if b, err := os.ReadFile(restored); err != nil || string(b) != "hub-secret-value" || mode(t, restored) != 0o600 {
		t.Fatal("included file not restored", err)
	}
	conn, err := pgx.Connect(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	var text string
	var found bool
	if err := conn.QueryRow(ctx, `SELECT text, search @@ 'dark'::tsquery FROM memories`).Scan(&text, &found); err != nil || text != secretNote || !found {
		t.Fatal(text, found, err)
	}

	if _, err := Restore(ctx, RestoreOptions{Identity: f.key, In: f.file, DatabaseURL: target}); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("non-empty target: %v", err)
	}

	other := filepath.Join(t.TempDir(), "other")
	if _, err := Keygen(other); err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(other, f.file); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("wrong key: %v", err)
	}
	fresh := emptyDB(t)
	damaged := filepath.Join(t.TempDir(), "damaged")
	flipped := append([]byte(nil), raw...)
	flipped[len(flipped)-40] ^= 1
	for name, content := range map[string][]byte{
		"truncated": raw[:len(raw)-1], "half": raw[:len(raw)/2], "flipped": flipped,
		"appended": append(append([]byte(nil), raw...), 0), "garbage": []byte("not a backup"), "empty": {},
	} {
		if err := os.WriteFile(damaged, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(f.key, damaged); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := Restore(ctx, RestoreOptions{Identity: f.key, In: damaged, DatabaseURL: fresh}); !errors.Is(err, ErrDamaged) {
			t.Errorf("%s restore: %v", name, err)
		}
	}
	// The refused restores left the database empty.
	if _, err := Restore(ctx, RestoreOptions{Identity: f.key, In: f.file, DatabaseURL: fresh}); err != nil {
		t.Fatal(err)
	}
}

// A well encrypted archive whose content disagrees with its manifest.
func TestManifestMismatch(t *testing.T) {
	f := setup(t)
	m := f.create(t)
	work := t.TempDir()
	_, paths, err := open(f.key, f.file, work)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := age.ParseX25519Recipient(f.recipient)
	if err != nil {
		t.Fatal(err)
	}
	rewrite := func(change func(*Manifest)) string {
		c := *m
		c.Members = append([]Member(nil), m.Members...)
		c.Tables = map[string]int64{}
		for k, v := range m.Tables {
			c.Tables[k] = v
		}
		change(&c)
		out := filepath.Join(t.TempDir(), "x.age")
		w, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if err := writeArchive(w, recipient, &c, paths[dumpName], nil); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if _, err := Verify(f.key, rewrite(func(c *Manifest) { c.Members[0].SHA256 = strings.Repeat("0", 64) })); !errors.Is(err, ErrDamaged) {
		t.Fatalf("member hash: %v", err)
	}
	report, err := Restore(context.Background(), RestoreOptions{Identity: f.key, DatabaseURL: emptyDB(t),
		In: rewrite(func(c *Manifest) { c.Tables["memories"] = 2 })})
	if !errors.Is(err, ErrMismatch) || report == nil || report.CountsOK || !report.DigestsOK {
		t.Fatalf("counts: %+v %v", report, err)
	}
}

func TestCreateDuringWrites(t *testing.T) {
	f := setup(t)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				f.exec(`INSERT INTO memories(space_id,author_id,text) SELECT space_id,author_id,'x' FROM memories LIMIT 1`)
			}
		}
	}()
	f.create(t)
	close(stop)
	<-done
	report, err := Restore(context.Background(), RestoreOptions{Identity: f.key, In: f.file, DatabaseURL: emptyDB(t)})
	if err != nil || !report.CountsOK || !report.DigestsOK {
		t.Fatalf("snapshot inconsistent: %+v %v", report, err)
	}
}

func TestFailedCreateLeavesNothing(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	o := CreateOptions{DatabaseURL: f.source, Recipient: f.recipient, Out: f.file}

	bad := o
	bad.Recipient = "age1nonsense"
	if _, err := Create(ctx, bad); err == nil {
		t.Fatal("bad recipient accepted")
	}
	for _, inc := range []Include{{"../x", f.key}, {"/abs", f.key}, {"a/../../b", f.key}, {"ok", "/does/not/exist"}} {
		bad = o
		bad.Includes = []Include{inc}
		if _, err := Create(ctx, bad); err == nil {
			t.Fatalf("include %+v accepted", inc)
		}
	}
	u, _ := url.Parse(f.source)
	u.User = url.UserPassword(u.User.Username(), "wrong-password-value")
	bad = o
	bad.DatabaseURL = u.String()
	if _, err := Create(ctx, bad); err == nil || strings.Contains(err.Error(), "wrong-password-value") {
		t.Fatalf("bad password: %v", err)
	}
	t.Setenv("HUB_PG_DUMP", "/usr/bin/false")
	if _, err := Create(ctx, o); err == nil {
		t.Fatal("failing pg_dump accepted")
	}
	entries, err := os.ReadDir(filepath.Dir(f.file))
	if err != nil || len(entries) != 1 { // only the key
		t.Fatal("leftovers after failed create", entries, err)
	}
}

// A failed sync or close must not publish the archive under its final name,
// where retention would count it.
func TestUnflushedBackupIsNotPublished(t *testing.T) {
	f := setup(t)
	real := syncFile
	defer func() { syncFile = real }()
	for name, hook := range map[string]func(*os.File) error{
		"file sync": func(x *os.File) error {
			if st, err := x.Stat(); err != nil || !st.IsDir() {
				return errors.New("sync failed")
			}
			return x.Sync()
		},
		"close": func(x *os.File) error { // the later Close reports the error
			if st, err := x.Stat(); err != nil || !st.IsDir() {
				return x.Close()
			}
			return x.Sync()
		},
		"directory sync": func(x *os.File) error {
			if st, err := x.Stat(); err != nil || st.IsDir() {
				return errors.New("sync failed")
			}
			return x.Sync()
		},
	} {
		syncFile = hook
		_, err := Create(context.Background(), CreateOptions{DatabaseURL: f.source, Recipient: f.recipient, Out: f.file})
		if err == nil {
			t.Errorf("%s: no error", name)
		}
		left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.file), "*"))
		if len(left) != 1 { // the recovery key of the fixture
			t.Errorf("%s: left behind %v", name, left)
		}
		os.Remove(f.file)
	}
}

// Release 1.2.0 computes the digests of memories and attachments only and
// compares the whole map, so the manifest must not declare more there; what was
// added since lies in a field it does not read. The new reader accepts its
// manifests and checks everything a manifest declares.
func TestDigestsStayExchangeableWith120(t *testing.T) {
	f := setup(t)
	m := f.create(t)
	if got := slices.Sorted(maps.Keys(m.Digests)); !slices.Equal(got, []string{"attachments", "memories"}) {
		t.Fatalf("digests 1.2.0 compares: %v", got)
	}
	if got := slices.Sorted(maps.Keys(m.ExtraDigests)); !slices.Equal(got, []string{"files", "objects"}) {
		t.Fatalf("extra digests: %v", got)
	}
	work := t.TempDir()
	_, paths, err := open(f.key, f.file, work)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := age.ParseX25519Recipient(f.recipient)
	if err != nil {
		t.Fatal(err)
	}
	restore := func(change func(*Manifest)) error {
		c := *m
		c.Digests, c.ExtraDigests = maps.Clone(m.Digests), maps.Clone(m.ExtraDigests)
		change(&c)
		out := filepath.Join(t.TempDir(), "x.age")
		w, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if err := writeArchive(w, recipient, &c, paths[dumpName], nil); err != nil {
			t.Fatal(err)
		}
		_, err = Restore(context.Background(), RestoreOptions{Identity: f.key, DatabaseURL: emptyDB(t), In: out})
		return err
	}
	if err := restore(func(c *Manifest) { c.ExtraDigests = nil }); err != nil {
		t.Fatalf("a manifest of 1.2.0 over a newer schema: %v", err)
	}
	for name, change := range map[string]func(*Manifest){
		"extra digest":   func(c *Manifest) { c.ExtraDigests["objects"] = strings.Repeat("0", 64) },
		"old digest":     func(c *Manifest) { c.Digests["memories"] = strings.Repeat("0", 64) },
		"missing digest": func(c *Manifest) { delete(c.Digests, "memories") },
		"unknown table":  func(c *Manifest) { c.ExtraDigests["nothing"] = strings.Repeat("0", 64) },
	} {
		if err := restore(change); !errors.Is(err, ErrMismatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
