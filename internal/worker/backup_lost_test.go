package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

// Ways a finished backup stops being usable.
var spoiledBackups = map[string]func(dir string) error{
	"damaged file": func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "files", "automations.yaml"), []byte("x"), 0o600)
	},
	"damaged manifest": func(dir string) error {
		return os.WriteFile(filepath.Join(dir, manifestName), []byte("{"), 0o600)
	},
	"missing manifest": func(dir string) error { return os.Remove(filepath.Join(dir, manifestName)) },
}

// lostBackupAfterWrite leaves what a process leaves that wrote every file, loaded
// nothing and died, after which its backup became unusable.
func lostBackupAfterWrite(t *testing.T, spoil func(string) error) (*fixture, *splitHA) {
	t.Helper()
	f, h := twoDomains(t)
	dies(h.quick(t, f), f, false, "written:scripts.yaml")
	if err := spoil(filepath.Join(f.backup, "prop-1")); err != nil {
		t.Fatal(err)
	}
	return f, h
}

// N45: without a way back nothing is loaded; what already runs is only noted.
func TestNoLoadWithoutBackup(t *testing.T) {
	for name, spoil := range spoiledBackups {
		for _, reconcile := range []bool{true, false} {
			claim := map[bool]string{true: "/takeover", false: "/first claim"}[reconcile]
			t.Run(name+claim+"/not loaded", func(t *testing.T) {
				f, h := lostBackupAfterWrite(t, spoil)
				got := f.run(h.quick(t, f), reconcile)
				want(t, got, domain.OutcomeRollbackRequired)
				h.expectReloads(t, 0, 0)
				f.expectBoth(*f.files[0].After, scriptAfter)
				if !strings.Contains(got.ErrorMessage, "záloha") {
					t.Fatal(got.ErrorMessage)
				}
			})
			t.Run(name+claim+"/loaded", func(t *testing.T) {
				f, h := lostBackupAfterWrite(t, spoil)
				postReload(t, h, "automation")
				postReload(t, h, "script")
				want(t, f.run(h.quick(t, f), reconcile), domain.OutcomeApplied)
				h.expectReloads(t, 1, 1) // only the two the test sent
			})
		}
	}
}

// N45: whatever is on disk, an interrupted write without a backup is neither
// deployed again nor reported as never written.
func TestLostBackupNeverStartsAgain(t *testing.T) {
	const edited = "- id: a\n  alias: Ruční úprava\n  actions: []\n"
	cases := map[string]struct {
		disk     func(f *fixture)
		mayStart bool
	}{
		"original on disk":    {func(f *fixture) { f.write("automations.yaml", heater); f.write("scripts.yaml", scriptBefore) }, true},
		"original, lapsed":    {func(f *fixture) { f.write("automations.yaml", heater); f.write("scripts.yaml", scriptBefore) }, false},
		"half written":        {func(f *fixture) { f.write("scripts.yaml", scriptBefore) }, true},
		"edited":              {func(f *fixture) { f.write("automations.yaml", edited) }, true},
		"unreadable":          {func(f *fixture) { replaceByDir(f, "scripts.yaml") }, true},
		"verification failed": {func(f *fixture) { markFailed(f) }, true},
		"failed, then put back": {func(f *fixture) {
			markFailed(f)
			f.write("automations.yaml", heater)
			f.write("scripts.yaml", scriptBefore)
		}, true},
	}
	for name, c := range cases {
		for _, reconcile := range []bool{true, false} {
			claim := map[bool]string{true: "/takeover", false: "/first claim"}[reconcile]
			t.Run(name+claim, func(t *testing.T) {
				f, h := lostBackupAfterWrite(t, spoiledBackups["damaged file"])
				if name == "verification failed" {
					// The change runs, but it had already failed verification.
					postReload(t, h, "automation")
					postReload(t, h, "script")
				}
				before := h.reloads()
				c.disk(f)
				disk := f.read("automations.yaml") + f.read("scripts.yaml")
				a := f.assignment(reconcile)
				a.Plan.MayStart = c.mayStart
				got := h.quick(t, f).Handle(t.Context(), a, &phases{})
				want(t, got, domain.OutcomeRollbackRequired)
				h.expectReloads(t, before["automation"], before["script"])
				if f.read("automations.yaml")+f.read("scripts.yaml") != disk {
					t.Fatal("written")
				}
				if !exists(filepath.Join(f.backup, "prop-1", writingName)) {
					t.Fatal("trace of the write removed")
				}
			})
		}
	}
}

func replaceByDir(f *fixture, name string) {
	p := filepath.Join(f.target, name)
	if err := errors.Join(os.Remove(p), os.Mkdir(p, 0o755)); err != nil {
		f.t.Fatal(err)
	}
}

func markFailed(f *fixture) {
	if err := os.WriteFile(filepath.Join(f.backup, "prop-1", verifyFailedName), []byte("1"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// N45: the proposed content made by someone else is not loaded by the applier.
func TestSameContentFromElsewhereIsNotLoaded(t *testing.T) {
	cases := map[string]struct {
		prepared, reconcile bool // prepared: a backup exists, nothing was written
		want                domain.Outcome
	}{
		"first claim":             {false, false, domain.OutcomeBaseChanged},
		"first claim with backup": {true, false, domain.OutcomeBaseChanged},
		"takeover with backup":    {true, true, domain.OutcomeBaseChanged},
		"takeover without backup": {false, true, domain.OutcomeRollbackRequired},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, h := twoDomains(t)
			if c.prepared {
				dies(h.quick(t, f), f, false, "backup-done")
			}
			f.write("automations.yaml", *f.files[0].After)
			f.write("scripts.yaml", scriptAfter)
			got := f.run(h.quick(t, f), c.reconcile)
			want(t, got, c.want)
			h.expectReloads(t, 0, 0)
			f.expectBoth(*f.files[0].After, scriptAfter)
			if c.want == domain.OutcomeBaseChanged && !strings.Contains(got.Summary, "nenačetl") {
				t.Fatal(got.Summary)
			}
		})
	}
}

// A marker that cannot be looked at must not pass for a write that never began.
func TestUnreadableMarkerCountsAsPresent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(dir, "missing")) {
		t.Fatal("a missing marker exists")
	}
	if !exists(filepath.Join(dir, "file", writingName)) { // ENOTDIR
		t.Fatal("an unreadable marker passed for a missing one")
	}
}
