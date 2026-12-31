package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

type fixture struct {
	t              *testing.T
	target, backup string
	files          []domain.FileChange
	v              *fakeVerifier
}

type fakeVerifier struct {
	check, reload, confirm func() error
	checks, reloads        int
	broken, baseline       []string
}

func (f *fakeVerifier) Check(context.Context) error {
	f.checks++
	if f.check != nil {
		return f.check()
	}
	return nil
}
func (f *fakeVerifier) Unavailable(context.Context) ([]string, error) { return f.broken, nil }
func (f *fakeVerifier) SetBaseline(broken []string)                   { f.baseline = broken }
func (f *fakeVerifier) ReloadDomains(context.Context, []string) error {
	f.reloads++
	if f.reload != nil {
		return f.reload()
	}
	return nil
}
func (f *fakeVerifier) Confirm(context.Context, []domain.FileChange) error {
	if f.confirm != nil {
		return f.confirm()
	}
	return nil
}

const (
	autoBefore = "- id: a\n  alias: Ohřev vody\n  at: \"22:00:00\"\n  actions: []\n"
	autoAfter  = "- id: a\n  alias: Ohřev vody\n  at: \"23:00:00\"\n  actions: []\n"
	pkgAfter   = "script:\n  s:\n    sequence: []\n"
)

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir(), v: &fakeVerifier{}}
	f.write("automations.yaml", autoBefore)
	f.files = []domain.FileChange{
		{Path: "automations.yaml", Before: ptr(autoBefore), After: ptr(autoAfter)},
		{Path: "packages/new.yaml", After: ptr(pkgAfter)},
	}
	return f
}

func (f *fixture) write(name, content string) {
	f.t.Helper()
	p := filepath.Join(f.target, name)
	if err := errors.Join(os.MkdirAll(filepath.Dir(p), 0o755), os.WriteFile(p, []byte(content), 0o640)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(f.target, name))
	if err != nil {
		return "<absent>"
	}
	return string(raw)
}

func (f *fixture) expect(auto, pkg string) {
	f.t.Helper()
	if got := f.read("automations.yaml"); got != auto {
		f.t.Fatalf("automations.yaml = %q", got)
	}
	if got := f.read("packages/new.yaml"); got != pkg {
		f.t.Fatalf("packages/new.yaml = %q", got)
	}
}

func (f *fixture) applier() *Applier {
	f.t.Helper()
	a, err := NewApplier(f.target, f.backup, reviewPolicy(), f.v)
	if err != nil {
		f.t.Fatal(err)
	}
	return a
}

func (f *fixture) assignment(reconcile bool) *domain.Assignment {
	return &domain.Assignment{TaskID: "task-1", Operation: domain.OpApply, Type: domain.TaskHAPropose, Plan: &domain.ApplyPlan{MayStart: true,
		ProposalID: "prop-1", BaseRevision: domain.BaseRevision(f.files),
		Fingerprint: domain.Fingerprint("task-1", f.files), Files: f.files, Reconcile: reconcile,
	}}
}

func (f *fixture) run(a *Applier, reconcile bool) domain.WorkResult {
	return a.Handle(context.Background(), f.assignment(reconcile), &phases{})
}

func want(t *testing.T, got domain.WorkResult, outcome domain.Outcome) {
	t.Helper()
	if got.Outcome != outcome {
		t.Fatalf("outcome = %q (%s), want %q", got.Outcome, got.ErrorMessage, outcome)
	}
}

func TestApplySuccessAndRepeat(t *testing.T) {
	f := newFixture(t)
	a := f.applier()
	want(t, f.run(a, false), domain.OutcomeApplied)
	f.expect(autoAfter, pkgAfter)
	st, err := os.Stat(filepath.Join(f.target, "automations.yaml"))
	if err != nil || st.Mode().Perm() != 0o640 {
		t.Fatalf("mode not preserved: %v %v", st.Mode(), err)
	}
	backup, err := os.ReadFile(filepath.Join(f.backup, "prop-1", "files", "automations.yaml"))
	if err != nil || string(backup) != autoBefore {
		t.Fatalf("backup: %q %v", backup, err)
	}
	// A repeated claim only verifies.
	want(t, f.run(a, true), domain.OutcomeApplied)
	f.expect(autoAfter, pkgAfter)
	left, _ := filepath.Glob(filepath.Join(f.target, ".hubtmp-*"))
	if len(left) != 0 {
		t.Fatal(left)
	}
}

func TestApplyRefusals(t *testing.T) {
	cases := map[string]struct {
		setup   func(f *fixture, a *domain.Assignment)
		outcome domain.Outcome
		code    string
	}{
		"changed content after approval": {func(f *fixture, a *domain.Assignment) {
			files := append([]domain.FileChange(nil), a.Plan.Files...)
			files[0].After = ptr(autoAfter + "# tampered\n")
			a.Plan.Files = files
		}, domain.OutcomeFailed, "fingerprint_mismatch"},
		"other task": {func(f *fixture, a *domain.Assignment) { a.TaskID = "task-2" }, domain.OutcomeFailed, "fingerprint_mismatch"},
		"base changed": {func(f *fixture, a *domain.Assignment) { f.write("automations.yaml", "- id: other\n") },
			domain.OutcomeBaseChanged, ""},
		"broken config already": {func(f *fixture, a *domain.Assignment) {
			f.v.check = func() error { return errors.New("invalid") }
		}, domain.OutcomeFailed, "config_invalid"},
		"bad proposal id": {func(f *fixture, a *domain.Assignment) { a.Plan.ProposalID = "../x" }, domain.OutcomeFailed, "invalid_plan"},
		"reconcile, unknown state, no backup": {func(f *fixture, a *domain.Assignment) {
			f.write("automations.yaml", "- id: other\n")
			a.Plan.Reconcile = true
		}, domain.OutcomeRollbackRequired, "rollback_required"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			a := f.assignment(false)
			c.setup(f, a)
			before := f.read("automations.yaml")
			got := f.applier().Handle(context.Background(), a, &phases{})
			want(t, got, c.outcome)
			if got.ErrorCode != c.code {
				t.Fatalf("code %q", got.ErrorCode)
			}
			f.expect(before, "<absent>")
		})
	}
}

func TestApplyRefusesForbiddenTargets(t *testing.T) {
	for name, path := range map[string]string{"secrets": "secrets.yaml", "storage": ".storage/auth", "escape": "../x.yaml"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.files = []domain.FileChange{{Path: path, After: ptr("a: 1\n")}}
			want(t, f.run(f.applier(), false), domain.OutcomeFailed)
			if f.v.reloads != 0 {
				t.Fatal("reloaded")
			}
		})
	}
	t.Run("protected domain", func(t *testing.T) {
		f := newFixture(t)
		f.files[0].After = ptr(autoAfter + "  action: lock.unlock\n")
		want(t, f.run(f.applier(), false), domain.OutcomeFailed)
		f.expect(autoBefore, "<absent>")
	})
	for name, link := range map[string]string{"file link": "automations.yaml", "dir link": "packages"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			outside := t.TempDir()
			victim := filepath.Join(outside, "new.yaml")
			if err := os.WriteFile(victim, []byte(autoBefore), 0o600); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(f.target, link))
			dest := victim
			if link == "packages" {
				dest = outside
			}
			if err := os.Symlink(dest, filepath.Join(f.target, link)); err != nil {
				t.Fatal(err)
			}
			want(t, f.run(f.applier(), false), domain.OutcomeFailed)
			if raw, _ := os.ReadFile(victim); string(raw) != autoBefore {
				t.Fatalf("outside file written: %q", raw)
			}
		})
	}
	t.Run("backups inside target", func(t *testing.T) {
		f := newFixture(t)
		if _, err := NewApplier(f.target, filepath.Join(f.target, "backups"), reviewPolicy(), f.v); err == nil {
			t.Fatal("accepted")
		}
	})
}

func TestApplyFailureRestores(t *testing.T) {
	deployed := func(f *fixture) bool { return f.read("automations.yaml") == autoAfter }
	stages := map[string]func(f *fixture){
		"check":   func(f *fixture) { f.v.check = func() error { return failIf(deployed(f)) } },
		"reload":  func(f *fixture) { f.v.reload = func() error { return failIf(deployed(f)) } },
		"confirm": func(f *fixture) { f.v.confirm = func() error { return failIf(deployed(f)) } },
	}
	for name, setup := range stages {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			setup(f)
			a := f.applier()
			want(t, f.run(a, false), domain.OutcomeRolledBack)
			f.expect(autoBefore, "<absent>")
			// Reconciling afterwards never deploys again.
			want(t, f.run(a, true), domain.OutcomeRolledBack)
			f.expect(autoBefore, "<absent>")
		})
	}
	t.Run("restored but not confirmed", func(t *testing.T) {
		f := newFixture(t)
		f.v.confirm = func() error { return errors.New("not loaded") }
		want(t, f.run(f.applier(), false), domain.OutcomeRollbackRequired)
		f.expect(autoBefore, "<absent>")
	})
	t.Run("restore cannot be verified", func(t *testing.T) {
		f := newFixture(t)
		broken := false
		f.v.check = func() error {
			broken = broken || deployed(f)
			return failIf(broken)
		}
		want(t, f.run(f.applier(), false), domain.OutcomeRollbackRequired)
		f.expect(autoBefore, "<absent>")
	})
	t.Run("restore write fails", func(t *testing.T) {
		f := newFixture(t)
		f.v.confirm = func() error {
			// Make restoring automations.yaml impossible.
			p := filepath.Join(f.target, "automations.yaml")
			return errors.Join(os.Remove(p), os.Mkdir(p, 0o755), errors.New("fail"))
		}
		want(t, f.run(f.applier(), false), domain.OutcomeRollbackRequired)
	})
	t.Run("write error midway", func(t *testing.T) {
		f := newFixture(t)
		a := f.applier()
		a.hook = func(p string) error { return failIf(p == "written:automations.yaml") }
		want(t, f.run(a, false), domain.OutcomeRolledBack)
		f.expect(autoBefore, "<absent>")
	})
	t.Run("backup cannot be made", func(t *testing.T) {
		f := newFixture(t)
		a := f.applier()
		a.hook = func(p string) error { return failIf(p == "backup-files") }
		want(t, f.run(a, false), domain.OutcomeFailed)
		f.expect(autoBefore, "<absent>")
	})
}

func failIf(b bool) error {
	if b {
		return errors.New("injected")
	}
	return nil
}

// crash runs the applier and stops it dead at the given point, as a power cut
// would: no cleanup by the applier itself.
func crash(t *testing.T, f *fixture, point string) {
	t.Helper()
	a := f.applier()
	hit := false
	a.hook = func(p string) error {
		if p == point {
			hit = true
			panic("crash")
		}
		return nil
	}
	func() {
		defer func() { recover() }()
		f.run(a, false)
	}()
	if !hit {
		t.Fatalf("point %s not reached", point)
	}
}

func TestApplyCrashRecovery(t *testing.T) {
	for point, outcome := range map[string]domain.Outcome{
		"backup-files":              domain.OutcomeApplied, // incomplete backup is redone
		"backup-done":               domain.OutcomeApplied,
		"before-write":              domain.OutcomeApplied,
		"written:automations.yaml":  domain.OutcomeRolledBack, // half written: go back, do not guess
		"written:packages/new.yaml": domain.OutcomeApplied,    // complete: verify only
	} {
		t.Run(point, func(t *testing.T) {
			f := newFixture(t)
			crash(t, f, point)
			want(t, f.run(f.applier(), true), outcome)
			if outcome == domain.OutcomeApplied {
				f.expect(autoAfter, pkgAfter)
			} else {
				f.expect(autoBefore, "<absent>")
			}
		})
	}
	t.Run("crash during restore", func(t *testing.T) {
		f := newFixture(t)
		f.v.confirm = func() error { return failIf(f.read("automations.yaml") == autoAfter) }
		crash(t, f, "restored:automations.yaml")
		f.v.confirm = nil
		want(t, f.run(f.applier(), true), domain.OutcomeRolledBack)
		f.expect(autoBefore, "<absent>")
	})
	t.Run("complete but invalid after crash", func(t *testing.T) {
		f := newFixture(t)
		crash(t, f, "written:packages/new.yaml")
		f.v.check = func() error { return failIf(f.read("automations.yaml") == autoAfter) }
		f.v.confirm = func() error { return failIf(f.v.reloads == 0) } // nothing has loaded it yet
		want(t, f.run(f.applier(), true), domain.OutcomeRolledBack)
		f.expect(autoBefore, "<absent>")
	})
	t.Run("manual edit before anything was written", func(t *testing.T) {
		f := newFixture(t)
		crash(t, f, "backup-done")
		f.write("automations.yaml", "- id: manual\n")
		want(t, f.run(f.applier(), true), domain.OutcomeBaseChanged)
		f.expect("- id: manual\n", "<absent>")
	})
	t.Run("manual edit after partial write is kept aside", func(t *testing.T) {
		f := newFixture(t)
		crash(t, f, "written:automations.yaml")
		f.write("automations.yaml", "- id: manual\n")
		// The edit is neither old nor new: nothing is overwritten.
		want(t, f.run(f.applier(), true), domain.OutcomeRollbackRequired)
		f.expect("- id: manual\n", "<absent>")
		kept, err := os.ReadFile(filepath.Join(f.backup, "prop-1", "found", "automations.yaml"))
		if err != nil || string(kept) != "- id: manual\n" {
			t.Fatalf("%q %v", kept, err)
		}
	})
	t.Run("corrupted backup", func(t *testing.T) {
		f := newFixture(t)
		crash(t, f, "written:automations.yaml")
		if err := os.WriteFile(filepath.Join(f.backup, "prop-1", "files", "automations.yaml"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		want(t, f.run(f.applier(), true), domain.OutcomeRollbackRequired)
		f.expect(autoAfter, "<absent>")
	})
}

func TestApplyCancelledBeforeWriting(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := f.applier().Handle(ctx, f.assignment(false), &phases{})
	want(t, got, "")
	f.expect(autoBefore, "<absent>")
}

func TestDemoVerifierMarkers(t *testing.T) {
	for marker, outcome := range map[string]domain.Outcome{
		"[demo:apply-fail]":    domain.OutcomeRolledBack,
		"[demo:rollback-fail]": domain.OutcomeRollbackRequired,
	} {
		f := newFixture(t)
		f.files[0].After = ptr(autoAfter + "# " + marker + "\n")
		a, err := NewApplier(f.target, f.backup, reviewPolicy(), &DemoVerifier{Dir: f.target})
		if err != nil {
			t.Fatal(err)
		}
		want(t, f.run(a, false), outcome)
		f.expect(autoBefore, "<absent>")
	}
	f := newFixture(t)
	v := &DemoVerifier{Dir: f.target}
	f.write("secrets.yaml", "broken: [")
	if err := v.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.write("scripts.yaml", "a: [\n")
	if err := v.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "scripts.yaml") {
		t.Fatal(err)
	}
}
