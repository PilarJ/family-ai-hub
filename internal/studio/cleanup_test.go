package studio

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func age(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func runUntilStarted(t *testing.T, cfg *Config) {
	t.Helper()
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // only the start-up matters
	if err := s.Run(ctx, "test"); err != nil {
		t.Fatal(err)
	}
}

// Review finding N7: a configured work_dir may hold the owner's own data.
func TestStartKeepsForeignDirectories(t *testing.T) {
	e := setup(t, "true")
	for _, dir := range []string{"run-archive", "familyhub-studio-runs-old/run-1"} {
		p := filepath.Join(e.cfg.WorkDir, dir)
		write(t, filepath.Join(p, "keep.txt"), "mine", 0o400)
		age(t, p)
	}
	before := fingerprint(t, filepath.Join(e.cfg.WorkDir, "run-archive"))
	runUntilStarted(t, e.cfg)
	if fingerprint(t, filepath.Join(e.cfg.WorkDir, "run-archive")) != before {
		t.Error("foreign directory changed")
	}
	if _, err := os.Stat(filepath.Join(e.cfg.WorkDir, "familyhub-studio-runs-old/run-1/keep.txt")); err != nil {
		t.Error(err)
	}
}

// Only an old, unused copy recorded by this installation may be deleted.
func TestStartRemovesOnlyOwnUnusedCopies(t *testing.T) {
	e := setup(t, "true")
	dir, id, err := runsDir(e.cfg.WorkDir)
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	write(t, filepath.Join(outside, recordName), id, 0o600)
	age(t, filepath.Join(outside, recordName))

	copyWith := func(name, record string, old bool) string {
		p := filepath.Join(dir, name)
		write(t, filepath.Join(p, "copy/file"), "x", 0o400)
		if record != "" {
			write(t, filepath.Join(p, recordName), record, 0o600)
			if old {
				age(t, filepath.Join(p, recordName))
			}
		}
		age(t, p)
		return p
	}
	stale := copyWith("run-stale", id, true)
	kept := []string{
		copyWith("run-fresh", id, false),
		copyWith("run-unrecorded", "", true),
		copyWith("run-other-install", "SOMEOTHERINSTALLATIONID", true),
		copyWith("archive", id, true),
		copyWith("run-used", id, true),
		outside,
	}
	lock, err := lockRecord(filepath.Join(dir, "run-used", recordName))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	linked := copyWith("run-linked-record", "", true)
	if err := os.Symlink(filepath.Join(outside, recordName), filepath.Join(linked, recordName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "run-link")); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, linked, filepath.Join(dir, "run-link"))

	runUntilStarted(t, e.cfg)
	if _, err := os.Lstat(stale); err == nil {
		t.Error("stale copy kept")
	}
	for _, p := range kept {
		if _, err := os.Lstat(p); err != nil {
			t.Error("removed:", filepath.Base(p))
		}
	}
}

func TestForeignRunsDirectoryIsRefused(t *testing.T) {
	for name, prepare := range map[string]func(t *testing.T, path string){
		"non-empty without marker": func(t *testing.T, path string) {
			write(t, filepath.Join(path, "run-1/keep"), "mine", 0o600)
			age(t, filepath.Join(path, "run-1"))
		},
		"symlink": func(t *testing.T, path string) {
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), path); err != nil {
				t.Fatal(err)
			}
		},
		"linked marker": func(t *testing.T, path string) {
			target := filepath.Join(t.TempDir(), "id")
			write(t, target, "SOMEOTHERINSTALLATIONID", 0o600)
			os.MkdirAll(path, 0o700)
			if err := os.Symlink(target, filepath.Join(path, markerName)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t, "true")
			path := filepath.Join(e.cfg.WorkDir, runsDirName)
			prepare(t, path)
			s, err := New(context.Background(), e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Run(context.Background(), "test"); err != errForeignRunsDir {
				t.Fatal("started:", err)
			}
			if _, err := newWorkspace(context.Background(), e.cfg.WorkDir, e.cfg.Projects["demo"]); err == nil {
				t.Error("copy created in a foreign directory")
			}
			if name == "non-empty without marker" {
				if _, err := os.Stat(filepath.Join(path, "run-1/keep")); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestConcurrentClaimsAgreeOnOneID(t *testing.T) {
	dir := t.TempDir()
	ids := make(chan string, 8)
	for range cap(ids) {
		go func() {
			_, id, err := runsDir(dir)
			if err != nil {
				t.Error(err)
			}
			ids <- id
		}()
	}
	first := <-ids
	for range cap(ids) - 1 {
		if id := <-ids; id != first {
			t.Error("different installation IDs")
		}
	}
}
