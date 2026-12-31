package worker

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/home"
)

// gate answers Start the way the Hub would and remembers what was on disk then.
type gate struct {
	phases
	err   error
	calls int
	seen  func()
}

func (g *gate) Start(context.Context) error {
	g.calls++
	if g.seen != nil {
		g.seen()
	}
	return g.err
}

// N4: the first write needs the Hub's permission, asked after the backup.
func TestStartBeforeFirstWrite(t *testing.T) {
	cases := map[string]struct {
		err  error
		want domain.Outcome
	}{
		"allowed":         {nil, domain.OutcomeApplied},
		"approval lapsed": {domain.ErrApprovalInvalid, domain.OutcomeNotStarted},
		"Hub unreachable": {errors.New("Hub nedostupný"), ""},
		"lease lost":      {domain.ErrLeaseLost, ""},
		"older Hub":       {&domain.Error{Code: "not_found", Status: http.StatusNotFound}, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			g := &gate{err: c.err}
			g.seen = func() {
				f.expect(autoBefore, "<absent>")
				if !exists(filepath.Join(f.backup, "prop-1", manifestName)) || exists(filepath.Join(f.backup, "prop-1", writingName)) {
					t.Fatal("asked at the wrong moment")
				}
			}
			got := f.applier().Handle(context.Background(), f.assignment(false), g)
			want(t, got, c.want)
			if g.calls != 1 {
				t.Fatalf("start asked %d times", g.calls)
			}
			if c.err != nil {
				f.expect(autoBefore, "<absent>")
				if exists(filepath.Join(f.backup, "prop-1", writingName)) {
					t.Fatal("marked as writing")
				}
			}
		})
	}
}

// countingHA is a fake Home Assistant that counts reload calls per domain.
type countingHA struct {
	*home.Sim
	url string
	mu  sync.Mutex
	n   map[string]int
	// noScripts hides the script.reload service.
	noScripts bool
}

func newCountingHA(t *testing.T, dir string) *countingHA {
	t.Helper()
	h := &countingHA{Sim: home.NewSim("tok"), n: map[string]int{}}
	h.SetConfigDir(dir)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, ok := strings.CutPrefix(r.URL.Path, "/api/services/"); ok {
			h.mu.Lock()
			h.n[strings.TrimSuffix(name, "/reload")]++
			h.mu.Unlock()
		}
		if h.noScripts && r.URL.Path == "/api/services" {
			_, _ = io.WriteString(w, `[{"domain":"automation","services":{"reload":{}}}]`)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

// applier is a fresh process: it knows nothing the predecessor kept in memory.
func (h *countingHA) applier(t *testing.T, f *fixture) *Applier {
	t.Helper()
	v, err := NewHAVerifier(h.url, "tok")
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewApplier(f.target, f.backup, reviewPolicy(), v)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func (h *countingHA) reloads() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]int{}
	for k, v := range h.n {
		out[k] = v
	}
	return out
}

func heaterFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir()}
	f.write("automations.yaml", heater)
	f.files = []domain.FileChange{{Path: "automations.yaml", Before: ptr(heater), After: ptr(strings.Replace(heater, "22:00:00", "23:00:00", 1))}}
	return f
}

// N23: one task loads each touched domain once, whoever finishes it.
func TestTakeoverDoesNotReloadAgain(t *testing.T) {
	once := map[string]int{"automation": 1}
	check := func(t *testing.T, h *countingHA, want map[string]int) {
		t.Helper()
		if got := h.reloads(); len(got) != len(want) || got["automation"] != want["automation"] || got["script"] != want["script"] {
			t.Fatalf("reloads = %v, want %v", got, want)
		}
	}
	t.Run("loaded, then the process died", func(t *testing.T) {
		f := heaterFixture(t)
		h := newCountingHA(t, f.target)
		want(t, f.run(h.applier(t, f), false), domain.OutcomeApplied)
		want(t, f.run(h.applier(t, f), true), domain.OutcomeApplied)
		check(t, h, once)
	})
	t.Run("written, not loaded", func(t *testing.T) {
		f := heaterFixture(t)
		h := newCountingHA(t, f.target)
		a := h.applier(t, f)
		a.hook = func(p string) error {
			if p == "written:automations.yaml" {
				panic("crash")
			}
			return nil
		}
		func() {
			defer func() { recover() }()
			f.run(a, false)
		}()
		want(t, f.run(h.applier(t, f), true), domain.OutcomeApplied)
		check(t, h, once)
	})
	t.Run("package with two domains", func(t *testing.T) {
		f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir()}
		f.write("automations.yaml", "[]\n")
		pkg := "automation:\n" + strings.ReplaceAll("  "+strings.ReplaceAll(strings.TrimSuffix(heater, "\n"), "\n", "\n  "), "id: h", "id: p") +
			"\nscript:\n  p:\n    sequence:\n      - delay: 5\n"
		f.files = []domain.FileChange{{Path: "packages/p.yaml", After: ptr(pkg)}}
		h := newCountingHA(t, f.target)
		want(t, f.run(h.applier(t, f), false), domain.OutcomeApplied)
		check(t, h, map[string]int{"automation": 1, "script": 1})
	})
}

// N23: what was broken before the first reload is remembered for a successor.
func TestBaselineSurvivesTheProcess(t *testing.T) {
	f := newFixture(t)
	f.v.broken = []string{"automation.old"}
	f.v.confirm = func() error { panic("crash") }
	func() {
		defer func() { recover() }()
		f.run(f.applier(), false)
	}()
	f.v.confirm = nil
	f.v.broken = []string{"automation.old", "automation.new"}
	f.v.baseline = nil
	want(t, f.run(f.applier(), true), domain.OutcomeApplied)
	if !slices.Equal(f.v.baseline, []string{"automation.old"}) || f.v.reloads != 1 {
		t.Fatalf("baseline = %v, reloads = %d", f.v.baseline, f.v.reloads)
	}
}

// N23: a restore that was already loaded is only confirmed.
func TestTakeoverOfFinishedRollback(t *testing.T) {
	f := newFixture(t)
	a := f.applier()
	f.v.confirm = func() error { return errors.New("not loaded") }
	a.hook = func(p string) error {
		if p == "restored:packages/new.yaml" {
			f.v.confirm = func() error { panic("crash") } // the predecessor dies after reloading the original
		}
		return nil
	}
	func() {
		defer func() { recover() }()
		f.run(a, false)
	}()
	f.expect(autoBefore, "<absent>")
	reloads := f.v.reloads
	f.v.confirm = nil
	want(t, f.run(f.applier(), true), domain.OutcomeRolledBack)
	if f.v.reloads != reloads {
		t.Fatalf("reloaded again: %d -> %d", reloads, f.v.reloads)
	}
	if _, err := os.Stat(filepath.Join(f.backup, "prop-1", verifyFailedName)); err != nil {
		t.Fatal(err)
	}
}

// The base is compared after the Hub was asked: the question takes a while.
func TestEditDuringStartIsNotOverwritten(t *testing.T) {
	f := newFixture(t)
	const edited = "- id: a\n  alias: Ruční úprava\n  actions: []\n"
	g := &gate{seen: func() { f.write("automations.yaml", edited) }}
	want(t, f.applier().Handle(context.Background(), f.assignment(false), g), domain.OutcomeBaseChanged)
	f.expect(edited, "<absent>")
	if exists(filepath.Join(f.backup, "prop-1", writingName)) {
		t.Fatal("marked as writing")
	}
}

// Home Assistant without a script reload service, as before the first script:
// a deployment is refused, the restore is decided by what is really loaded.
func TestMissingReloadService(t *testing.T) {
	const script = "p:\n  sequence:\n    - delay: 5\n"
	cases := map[string]domain.FileChange{
		"only scripts": {Path: "scripts.yaml", After: ptr(script)},
		// The automation reload of the fake loads scripts too, so only strictness
		// about the missing service can stop this one.
		"package": {Path: "packages/p.yaml", After: ptr("automation:\n" +
			strings.ReplaceAll("  "+strings.ReplaceAll(strings.TrimSuffix(heater, "\n"), "\n", "\n  "), "id: h", "id: p") +
			"\nscript:\n  p:\n    sequence:\n      - delay: 5\n")},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir()}
			f.write("automations.yaml", "[]\n")
			f.files = []domain.FileChange{change}
			h := newCountingHA(t, f.target)
			h.noScripts = true
			want(t, f.run(h.applier(t, f), false), domain.OutcomeRolledBack)
			if f.read(change.Path) != "<absent>" {
				t.Fatal("not restored")
			}
		})
	}
}
