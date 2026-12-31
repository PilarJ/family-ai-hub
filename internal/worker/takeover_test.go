package worker

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
)

const (
	scriptBefore = "p:\n  sequence:\n    - delay: 5\n"
	scriptAfter  = "p:\n  sequence:\n    - delay: 6\n"
)

// splitHA loads automations and scripts separately, as Home Assistant does, and
// can fail chosen requests.
type splitHA struct {
	*countingHA
	// fail answers 503 while it returns true; it sees every request.
	fail func(r *http.Request) bool
	// status is what a failed request answers, 503 unless set.
	status int
	// mode, when set, is the answer to GET /api/config.
	mode string
	// lose does the work and then answers 503.
	lose func(r *http.Request) bool
}

func newSplitHA(t *testing.T, f *fixture) *splitHA {
	t.Helper()
	loaded := t.TempDir()
	load := func(name string) {
		raw, err := os.ReadFile(filepath.Join(f.target, name))
		if err == nil {
			err = os.WriteFile(filepath.Join(loaded, name), raw, 0o600)
		}
		if err != nil {
			t.Error(err)
		}
	}
	load("automations.yaml")
	load("scripts.yaml")
	h := &splitHA{countingHA: newCountingHA(t, loaded)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		down := h.fail != nil && h.fail(r)
		lost := h.lose != nil && h.lose(r)
		mode := h.mode
		h.mu.Unlock()
		if !down && mode != "" && r.URL.Path == "/api/config" {
			_, _ = io.WriteString(w, mode)
			return
		}
		if down {
			http.Error(w, "down", cmp.Or(h.status, http.StatusServiceUnavailable))
			return
		}
		if name, ok := strings.CutPrefix(r.URL.Path, "/api/services/"); ok {
			load(strings.TrimSuffix(name, "/reload") + "s.yaml")
			h.mu.Lock()
			h.n[strings.TrimSuffix(name, "/reload")]++
			h.mu.Unlock()
		}
		if lost {
			h.Sim.ServeHTTP(httptest.NewRecorder(), r)
			http.Error(w, "lost", http.StatusServiceUnavailable)
			return
		}
		h.Sim.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h.url = srv.URL
	return h
}

func (h *splitHA) failWhen(f func(r *http.Request) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fail = f
}

// times fails the first n requests for path.
func times(path string, n int) func(*http.Request) bool {
	return func(r *http.Request) bool {
		if r.URL.Path != path || n == 0 {
			return false
		}
		n--
		return true
	}
}

func always(path string) func(*http.Request) bool { return times(path, -1) }

func (h *splitHA) quick(t *testing.T, f *fixture) *Applier {
	t.Helper()
	a := h.applier(t, f)
	a.pause = time.Millisecond
	return a
}

func (h *splitHA) expectReloads(t *testing.T, automation, script int) {
	t.Helper()
	if got := h.reloads(); got["automation"] != automation || got["script"] != script {
		t.Fatalf("reloads = %v, want automation %d, script %d", got, automation, script)
	}
}

func twoDomains(t *testing.T) (*fixture, *splitHA) {
	t.Helper()
	f := &fixture{t: t, target: t.TempDir(), backup: t.TempDir()}
	f.write("automations.yaml", heater)
	f.write("scripts.yaml", scriptBefore)
	f.files = []domain.FileChange{
		{Path: "automations.yaml", Before: ptr(heater), After: ptr(strings.Replace(heater, "22:00:00", "23:00:00", 1))},
		{Path: "scripts.yaml", Before: ptr(scriptBefore), After: ptr(scriptAfter)},
	}
	return f, newSplitHA(t, f)
}

func dies(a *Applier, f *fixture, reconcile bool, point string) {
	a.hook = func(p string) error {
		if p == point {
			panic("crash")
		}
		return nil
	}
	defer func() { _ = recover() }()
	f.run(a, reconcile)
}

func postReload(t *testing.T, h *splitHA, domain string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, h.url+"/api/services/"+domain+"/reload", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

// N23: a process that died between the two loads leaves only one to be done.
func TestTakeoverLoadsOnlyTheMissingDomain(t *testing.T) {
	f, h := twoDomains(t)
	dies(h.quick(t, f), f, false, "written:scripts.yaml")
	postReload(t, h, "automation") // what the predecessor still managed
	want(t, f.run(h.quick(t, f), true), domain.OutcomeApplied)
	h.expectReloads(t, 1, 1)
}

// N23: a passing error while looking is neither a reason to load nor to restore.
func TestPassingErrorWhileLooking(t *testing.T) {
	for _, path := range []string{"/api/config", "/api/states", "/api/websocket"} {
		t.Run("takeover"+path, func(t *testing.T) {
			f, h := twoDomains(t)
			want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
			h.failWhen(times(path, 2))
			want(t, f.run(h.quick(t, f), true), domain.OutcomeApplied)
			h.expectReloads(t, 1, 1)
		})
	}
	t.Run("first deployment", func(t *testing.T) {
		f, h := twoDomains(t)
		h.failWhen(times("/api/websocket", 2))
		want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
		h.expectReloads(t, 1, 1)
	})
	t.Run("lost answer to a reload", func(t *testing.T) {
		f, h := twoDomains(t)
		h.lose = times("/api/services/script/reload", 1)
		want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
		h.expectReloads(t, 1, 1)
	})
}

// N23: while the state stays unknown, nothing is loaded and nothing restored;
// the task is left for the next claim.
func TestUnknownStateIsLeftAlone(t *testing.T) {
	after := func(t *testing.T, f *fixture) {
		t.Helper()
		if f.read("automations.yaml") != *f.files[0].After || f.read("scripts.yaml") != scriptAfter {
			t.Fatal("changed back")
		}
		if exists(filepath.Join(f.backup, "prop-1", verifyFailedName)) {
			t.Fatal("marked as failed")
		}
	}
	for _, path := range []string{"/api/config", "/api/states", "/api/websocket", "/api/config/core/check_config"} {
		t.Run("takeover"+path, func(t *testing.T) {
			f, h := twoDomains(t)
			dies(h.quick(t, f), f, false, "written:scripts.yaml")
			h.failWhen(always(path))
			want(t, f.run(h.quick(t, f), true), "")
			h.expectReloads(t, 0, 0)
			after(t, f)
			h.failWhen(nil)
			want(t, f.run(h.quick(t, f), true), domain.OutcomeApplied)
			h.expectReloads(t, 1, 1)
		})
	}
	t.Run("first deployment", func(t *testing.T) {
		f, h := twoDomains(t)
		h.failWhen(always("/api/websocket"))
		want(t, f.run(h.quick(t, f), false), "")
		h.expectReloads(t, 1, 1)
		after(t, f)
		h.failWhen(nil)
		want(t, f.run(h.quick(t, f), true), domain.OutcomeApplied)
		h.expectReloads(t, 1, 1)
	})
}

// N23: a restore that cannot be looked at is finished by the next claim, which
// loads only what still differs from the original.
func TestRollbackAfterDeathBetweenDomains(t *testing.T) {
	f, h := twoDomains(t)
	dies(h.quick(t, f), f, false, "written:scripts.yaml")
	postReload(t, h, "automation")
	// Verification had failed and the files were restored, then the process died.
	if err := os.WriteFile(filepath.Join(f.backup, "prop-1", verifyFailedName), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("automations.yaml", heater)
	f.write("scripts.yaml", scriptBefore)
	h.failWhen(always("/api/websocket"))
	want(t, f.run(h.quick(t, f), true), "")
	h.expectReloads(t, 1, 0)
	h.failWhen(nil)
	want(t, f.run(h.quick(t, f), true), domain.OutcomeRolledBack)
	h.expectReloads(t, 2, 0)
}

// Looking takes time, so what is on disk is compared after it, right before the
// restore writes.
func TestEditWhileResumedRestoreLooksIsKept(t *testing.T) {
	const edited = "- id: a\n  alias: Ruční úprava\n  actions: []\n"
	f := newFixture(t)
	dies(f.applier(), f, false, "written:automations.yaml")
	if err := os.WriteFile(filepath.Join(f.backup, "prop-1", verifyFailedName), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write("automations.yaml", autoBefore)
	_ = os.Remove(filepath.Join(f.target, "packages", "new.yaml"))
	asked := 0
	f.v.confirm = func() error {
		// Someone edits during the first look; loading again does not help either.
		if asked++; asked == 1 {
			f.write("automations.yaml", edited)
		}
		if asked <= 2 {
			return errors.New("not loaded")
		}
		return nil
	}
	got := f.applier().Handle(context.Background(), f.assignment(true), &phases{})
	want(t, got, domain.OutcomeRollbackRequired)
	f.expect(edited, "<absent>")
}

// nth fails only the n-th request for path.
func nth(path string, n int) func(*http.Request) bool {
	return func(r *http.Request) bool {
		if r.URL.Path != path {
			return false
		}
		n--
		return n == 0
	}
}

// restoring prepares a task whose verification had failed: the change is on
// disk and loaded, the next claim has to take it back.
func restoring(t *testing.T) (*fixture, *splitHA) {
	t.Helper()
	f, h := twoDomains(t)
	dies(h.quick(t, f), f, false, "written:scripts.yaml")
	postReload(t, h, "automation")
	postReload(t, h, "script")
	if err := os.WriteFile(filepath.Join(f.backup, "prop-1", verifyFailedName), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f, h
}

func (f *fixture) expectBoth(automations, scripts string) {
	f.t.Helper()
	if f.read("automations.yaml") != automations || f.read("scripts.yaml") != scripts {
		f.t.Fatalf("on disk: %q, %q", f.read("automations.yaml"), f.read("scripts.yaml"))
	}
}

// N23: a passing error before or during a load is not a reason to restore. What
// is confirmed not to be loaded is loaded again.
func TestPassingErrorWhileLoading(t *testing.T) {
	// The second GET /api/states is the one inside the reload.
	faults := map[string]func() func(*http.Request) bool{
		"states":            func() func(*http.Request) bool { return nth("/api/states", 2) },
		"services":          func() func(*http.Request) bool { return nth("/api/services", 1) },
		"first domain lost": func() func(*http.Request) bool { return times("/api/services/automation/reload", 1) },
		"second domain":     func() func(*http.Request) bool { return times("/api/services/script/reload", 1) },
	}
	for name, fault := range faults {
		t.Run("deployment/"+name, func(t *testing.T) {
			f, h := twoDomains(t)
			h.failWhen(fault())
			want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
			h.expectReloads(t, 1, 1)
		})
		t.Run("restore/"+name, func(t *testing.T) {
			f, h := restoring(t)
			h.failWhen(fault())
			want(t, f.run(h.quick(t, f), true), domain.OutcomeRolledBack)
			h.expectReloads(t, 2, 2)
			f.expectBoth(heater, scriptBefore)
		})
	}
	t.Run("deployment/reload keeps failing", func(t *testing.T) {
		f, h := twoDomains(t)
		h.failWhen(always("/api/services/automation/reload"))
		want(t, f.run(h.quick(t, f), false), "")
		f.expectBoth(*f.files[0].After, scriptAfter)
		if exists(filepath.Join(f.backup, "prop-1", verifyFailedName)) {
			t.Fatal("marked as failed")
		}
		h.failWhen(nil)
		want(t, f.run(h.quick(t, f), true), domain.OutcomeApplied)
		h.expectReloads(t, 1, 1)
	})
	t.Run("restore/reload keeps failing", func(t *testing.T) {
		f, h := restoring(t)
		h.failWhen(always("/api/services/automation/reload"))
		want(t, f.run(h.quick(t, f), true), "")
		f.expectBoth(heater, scriptBefore)
		h.failWhen(nil)
		want(t, f.run(h.quick(t, f), true), domain.OutcomeRolledBack)
		h.expectReloads(t, 2, 2)
	})
}

const (
	haRecovery = `{"state":"RUNNING","recovery_mode":true}`
	haSafeMode = `{"state":"RUNNING","safe_mode":true}`
	haStarting = `{"state":"NOT_RUNNING"}`
)

// Recovery mode means Home Assistant did not accept its configuration.
func TestRecoveryMode(t *testing.T) {
	t.Run("before the first write", func(t *testing.T) {
		f, h := twoDomains(t)
		h.mode = haRecovery
		want(t, f.run(h.quick(t, f), false), domain.OutcomeFailed)
		f.expectBoth(heater, scriptBefore)
		h.expectReloads(t, 0, 0)
	})
	t.Run("after the write", func(t *testing.T) {
		f, h := twoDomains(t)
		a := h.quick(t, f)
		a.hook = func(p string) error {
			if p == "written:scripts.yaml" {
				h.mu.Lock()
				h.mode = haRecovery
				h.mu.Unlock()
			}
			return nil
		}
		want(t, f.run(a, false), domain.OutcomeRollbackRequired)
		f.expectBoth(heater, scriptBefore)
	})
	t.Run("takeover", func(t *testing.T) {
		f, h := twoDomains(t)
		dies(h.quick(t, f), f, false, "written:scripts.yaml")
		h.mode = haRecovery
		want(t, f.run(h.quick(t, f), true), domain.OutcomeRollbackRequired)
		f.expectBoth(heater, scriptBefore)
	})
}

// Nothing is written while the state before the first write cannot be told, and
// that is not a permanent failure.
func TestUnknownBeforeTheFirstWrite(t *testing.T) {
	for name, mode := range map[string]string{"safe mode": haSafeMode, "starting": haStarting, "unreachable": ""} {
		t.Run(name, func(t *testing.T) {
			f, h := twoDomains(t)
			if h.mode = mode; mode == "" {
				h.failWhen(always("/api/config/core/check_config"))
			}
			want(t, f.run(h.quick(t, f), false), "")
			f.expectBoth(heater, scriptBefore)
			if exists(filepath.Join(f.backup, "prop-1", writingName)) {
				t.Fatal("marked as writing")
			}
		})
	}
	t.Run("one passing error", func(t *testing.T) {
		f, h := twoDomains(t)
		h.failWhen(times("/api/config/core/check_config", 1))
		want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
	})
}

// A status Home Assistant chose for a reload is a refusal, unlike a lost answer:
// after it, a domain that does not run the change means restoring.
func TestRefusedReload(t *testing.T) {
	const reload = "/api/services/automation/reload"
	t.Run("deployment", func(t *testing.T) {
		f, h := twoDomains(t)
		h.status = http.StatusInternalServerError
		h.failWhen(always(reload))
		// The new configuration never loaded, so the original is what runs.
		want(t, f.run(h.quick(t, f), false), domain.OutcomeRolledBack)
		f.expectBoth(heater, scriptBefore)
	})
	t.Run("once", func(t *testing.T) {
		f, h := twoDomains(t)
		h.status = http.StatusInternalServerError
		h.failWhen(times(reload, 1))
		want(t, f.run(h.quick(t, f), false), domain.OutcomeApplied)
		h.expectReloads(t, 1, 1)
	})
	t.Run("restore", func(t *testing.T) {
		f, h := restoring(t)
		h.status = http.StatusInternalServerError
		h.failWhen(always(reload))
		want(t, f.run(h.quick(t, f), true), domain.OutcomeRollbackRequired)
		f.expectBoth(heater, scriptBefore)
	})
	for _, status := range []int{408, 429, 502, 503, 504} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f, h := twoDomains(t)
			h.status = status
			h.failWhen(always(reload))
			want(t, f.run(h.quick(t, f), false), "")
			f.expectBoth(*f.files[0].After, scriptAfter)
		})
	}
	t.Run("reading", func(t *testing.T) {
		f, h := twoDomains(t)
		h.status = http.StatusInternalServerError
		h.failWhen(always("/api/services"))
		want(t, f.run(h.quick(t, f), false), "")
		f.expectBoth(*f.files[0].After, scriptAfter)
	})
}
