package backup

import (
	"os"
	"path/filepath"
	"testing"
)

// settings/ is written by a service: a link there must not bring another file
// into the archive.
func TestIncludesRefuseLinksInSettings(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	// Left out and named, never followed: it must not stop the backup.
	refused := func(path, why string) {
		t.Helper()
		files, members, skipped, err := readIncludes([]Include{{Name: "settings/shared/entities.json", Path: path}})
		if err != nil || len(files) != 0 || len(members) != 0 || len(skipped) != 1 || skipped[0] != "settings/shared/entities.json" {
			t.Fatalf("%s: %d files, skipped %v, %v", why, len(files), skipped, err)
		}
	}
	refused(link, "symlink")
	hard := filepath.Join(dir, "hard")
	if err := os.Link(secret, hard); err != nil {
		t.Fatal(err)
	}
	refused(hard, "hard link")
	if err := os.Remove(hard); err != nil {
		t.Fatal(err)
	}
	refused(dir, "directory")
	refused(filepath.Join(dir, "gone"), "missing")
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(big, "over 1 MiB")
	if os.Geteuid() != 0 {
		unreadable := filepath.Join(dir, "unreadable")
		if err := os.WriteFile(unreadable, []byte("x"), 0); err != nil {
			t.Fatal(err)
		}
		refused(unreadable, "mode 000")
	}
	if _, members, skipped, err := readIncludes([]Include{{Name: "settings/shared/entities.json", Path: secret}}); err != nil || len(members) != 1 || skipped != nil {
		t.Fatal(skipped, err)
	}
	// The host's own files stay strict: a missing one fails the backup.
	if _, _, _, err := readIncludes([]Include{{Name: "secrets/secret_key", Path: filepath.Join(dir, "gone")}}); err == nil {
		t.Fatal("a missing secret was left out")
	}
}
