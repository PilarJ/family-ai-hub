package tunnel

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/settings"
)

// The fake cloudflared records its arguments and every start and stop. With a
// file "crash" next to the log it exits at once.
const fake = `#!/bin/sh
log="$(dirname "$0")/log"
[ ! -e "$(dirname "$0")/crash" ] || { echo crash >>"$log"; exit 1; }
trap 'echo stop >>"$log"; exit 0' TERM
for a; do last=$a; done
echo "start $* token=$(cat "$last")" >>"$log"
while :; do sleep 0.02; done
`

type world struct {
	t     *testing.T
	dir   string
	d     settings.Dir
	s     *Supervisor
	ready atomic.Bool
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, dir: t.TempDir(), d: settings.Dir(t.TempDir())}
	bin := filepath.Join(w.dir, "cloudflared")
	if err := os.WriteFile(bin, []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	w.s = New(Config{Settings: w.d, Bin: bin, StatusFile: filepath.Join(w.dir, "status.json"),
		Poll: 10 * time.Millisecond, MinBackoff: 100 * time.Millisecond, MaxBackoff: 400 * time.Millisecond,
		Ready: func(context.Context) bool { return w.ready.Load() }})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.s.Run(ctx); close(done) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("supervisor did not stop")
		}
	})
	return w
}

func (w *world) log() string {
	raw, _ := os.ReadFile(filepath.Join(w.dir, "log"))
	return string(raw)
}

func (w *world) wait(what string, ok func() bool) {
	w.t.Helper()
	for began := time.Now(); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Since(began) > 10*time.Second {
			w.t.Fatalf("timeout: %s; state %s; log %q", what, w.s.Status().State, w.log())
		}
	}
}

func (w *world) state(want string) {
	w.t.Helper()
	w.wait("state "+want, func() bool { return w.s.Status().State == want })
}

func (w *world) health() int {
	rec := httptest.NewRecorder()
	w.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	return rec.Code
}

func TestSupervisor(t *testing.T) {
	w := newWorld(t)
	token := strings.Repeat("A", 48)
	w.state(Off)
	if w.health() != 200 {
		t.Fatal("off on purpose must be healthy")
	}
	// Enabled without a token: still waiting.
	if err := w.d.SaveTunnel(settings.Tunnel{PublicURL: "https://hub.example.cz", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if w.log() != "" {
		t.Fatal("started without a token")
	}
	if err := w.d.SaveTunnelToken(token); err != nil {
		t.Fatal(err)
	}
	w.state(Connecting)
	w.wait("start", func() bool { return strings.Contains(w.log(), "start ") })
	want := "start tunnel --no-autoupdate --metrics 127.0.0.1:20241 run --token-file " + w.d.TunnelTokenPath() + " token=" + token
	if got := strings.TrimSpace(w.log()); got != want {
		t.Fatalf("arguments %q", got)
	}
	if w.health() == 200 {
		t.Fatal("healthy while not connected")
	}
	w.ready.Store(true)
	w.state(Connected)
	if w.health() != 200 {
		t.Fatal("connected is healthy")
	}
	w.wait("status file", func() bool { st, ok := ReadStatus(w.s.cfg.StatusFile); return ok && st.State == Connected })
	rec := httptest.NewRecorder()
	w.s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	body, _ := io.ReadAll(rec.Body)
	if !strings.Contains(string(body), `"state":"connected"`) || strings.Contains(string(body), token) {
		t.Fatalf("status %s", body)
	}

	// A new token restarts it.
	other := strings.Repeat("B", 48)
	if err := w.d.SaveTunnelToken(other); err != nil {
		t.Fatal(err)
	}
	w.wait("restart", func() bool { return strings.Contains(w.log(), "stop\n") && strings.Contains(w.log(), "token="+other) })

	// A broken file keeps the last good state.
	if err := os.MkdirAll(filepath.Join(string(w.d), "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(w.d), settings.TunnelFile), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if strings.Count(w.log(), "stop") != 1 || w.s.Status().State != Connected {
		t.Fatalf("broken file stopped the tunnel: %q", w.log())
	}

	if err := w.d.SaveTunnel(settings.Tunnel{PublicURL: "https://hub.example.cz"}); err != nil {
		t.Fatal(err)
	}
	w.state(Off)
	w.wait("stop", func() bool { return strings.Count(w.log(), "stop") == 2 })
}

func TestSupervisorBacksOffAfterFailure(t *testing.T) {
	w := newWorld(t)
	if err := os.WriteFile(filepath.Join(w.dir, "crash"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_ = w.d.SaveTunnelToken(strings.Repeat("A", 48))
	_ = w.d.SaveTunnel(settings.Tunnel{PublicURL: "https://hub.example.cz", Enabled: true})
	w.state(Failed)
	time.Sleep(500 * time.Millisecond)
	if n := strings.Count(w.log(), "crash"); n < 2 || n > 5 {
		t.Fatalf("%d attempts in half a second", n)
	}
	if err := os.Remove(filepath.Join(w.dir, "crash")); err != nil {
		t.Fatal(err)
	}
	w.ready.Store(true)
	w.state(Connected)
}

func TestStaleStatusFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	if _, ok := ReadStatus(path); ok {
		t.Fatal("missing file read")
	}
	_ = os.WriteFile(path, []byte(`{"state":"connected","since":"2026-01-01T00:00:00Z","at":"2026-01-01T00:00:00Z"}`), 0o600)
	if _, ok := ReadStatus(path); ok {
		t.Fatal("stale status trusted")
	}
}

// The question the web puts to the public service enables nothing.
func TestSupervisorIgnoresACandidate(t *testing.T) {
	w := newWorld(t)
	if err := w.d.SaveTunnelToken("token"); err != nil {
		t.Fatal(err)
	}
	if err := w.d.SaveCandidate(settings.Candidate{Nonce: "n", PublicURL: "https://hub.example.cz", At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if w.log() != "" || w.s.Status().State != Off {
		t.Fatalf("started on a candidate: %s %q", w.s.Status().State, w.log())
	}
}
