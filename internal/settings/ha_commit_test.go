package settings

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"familyhub/internal/home"
)

func copyOfToken(t *testing.T, d Dir) string {
	t.Helper()
	raw, err := os.ReadFile(d.path(HATokenFile))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// ha.json is the one point where a change takes effect. A failure of the copy
// after it is reported as what it is and is healed later.
func TestHACopyFailsAfterTheCommit(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.SaveHA("http://old.lan:8123", "old-token"); err != nil {
		t.Fatal(err)
	}
	// A directory in the way: the copy can be prepared but not moved there.
	if err := os.Remove(d.path(HATokenFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.path(HATokenFile), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	err := d.SaveHA("http://new.lan:8123", "new-token")
	h, readErr := d.HA()
	if readErr != nil {
		t.Fatal(readErr)
	}
	if h.Token != "new-token" || h.URL != "http://new.lan:8123" || !errors.Is(err, home.ErrNotSynced) {
		t.Fatalf("in force %q, reported %v", h.URL, err)
	}
	if err := os.RemoveAll(d.path(HATokenFile)); err != nil {
		t.Fatal(err)
	}
	if err := d.SyncHA(); err != nil {
		t.Fatal(err)
	}
	if got := copyOfToken(t, d); got != "new-token" {
		t.Fatalf("not healed: %q", got)
	}
	left, _ := filepath.Glob(filepath.Join(string(d), "ha", ".tmp-*"))
	if len(left) != 0 {
		t.Fatal("prepared copies left behind", left)
	}
}

// A removal that fails leaves the connection in force, and says so.
func TestHARemoveFails(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.SaveHA("http://ha.lan:8123", "token"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(d.path(HATokenFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(d.path(HATokenFile), "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveHA(); err == nil || errors.Is(err, home.ErrNotSynced) {
		t.Fatal("reported", err)
	}
	if h, err := d.HA(); err != nil || h.Token != "token" {
		t.Fatal("not in force any more", err)
	}
}

// Nothing is written for a layout that has no token in ha.json, and a
// disconnected installation keeps the copy the simulator needs.
func TestSyncHALeavesOtherLayoutsAlone(t *testing.T) {
	d := Dir(t.TempDir())
	if err := d.SyncHA(); err != nil {
		t.Fatal(err)
	}
	if err := d.write(HATokenFile, []byte("demo-token")); err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"", `{"url":"http://ha.lan:8123"}`} {
		if content != "" {
			if err := d.write(HAFile, []byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := d.SyncHA(); err != nil {
			t.Fatal(err)
		}
		if got := copyOfToken(t, d); got != "demo-token" {
			t.Fatalf("%q: copy %q", content, got)
		}
	}
}
