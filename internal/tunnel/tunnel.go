// Package tunnel runs cloudflared according to the settings: it waits without a
// token, restarts it on a change and stops it when remote access is off. The web
// never touches Docker; it only writes the files read here.
package tunnel

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"familyhub/internal/settings"
)

// States of the tunnel.
const (
	Off        = "off"
	Connecting = "connecting"
	Connected  = "connected"
	Failed     = "failed"
)

const (
	metricsAddr = "127.0.0.1:20241"
	stopGrace   = 10 * time.Second
	// staleAfter is how long a written status is believed.
	staleAfter = 15 * time.Second
)

// Status is served at /status and written for the private web.
type Status struct {
	State string    `json:"state"`
	Since time.Time `json:"since"`
	At    time.Time `json:"at"`
}

type Config struct {
	Settings   settings.Dir
	Bin        string // cloudflared
	StatusFile string // optional

	Poll, MinBackoff, MaxBackoff time.Duration
	// Ready reports a live connection to Cloudflare; nil asks cloudflared.
	Ready func(context.Context) bool
}

type Supervisor struct {
	cfg  Config
	want *settings.Cached[desired]

	mu     sync.Mutex
	status Status
}

// desired is what should run: nothing, or cloudflared with this token.
type desired struct{ token string }

func New(cfg Config) *Supervisor {
	if cfg.Poll <= 0 {
		cfg.Poll = settings.PollInterval
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = time.Second
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(time.Minute, cfg.MinBackoff)
	}
	if cfg.Ready == nil {
		cfg.Ready = ready
	}
	s := &Supervisor{cfg: cfg, status: Status{State: Off, Since: time.Now().UTC()}}
	s.want = settings.NewCached("tunnel", 0, func() (desired, error) {
		t, err := cfg.Settings.Tunnel()
		if err != nil || !t.Enabled {
			return desired{}, err
		}
		token, err := cfg.Settings.TunnelToken()
		return desired{token}, err
	})
	return s
}

func ready(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+metricsAddr+"/ready", nil)
	if err != nil {
		return false
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusOK
}

type process struct {
	cmd   *exec.Cmd
	token string
	began time.Time
	done  chan error
}

func (s *Supervisor) start(token string) (*process, error) {
	cmd := exec.Command(s.cfg.Bin, "tunnel", "--no-autoupdate", "--metrics", metricsAddr,
		"run", "--token-file", s.cfg.Settings.TunnelTokenPath())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=/tmp"}
	// A child must not hold Wait through an inherited pipe.
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	p := &process{cmd: cmd, token: token, began: time.Now(), done: make(chan error, 1)}
	go func() { p.done <- cmd.Wait() }()
	return p, nil
}

func (p *process) stop() {
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(stopGrace):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// Run supervises until ctx ends and then stops cloudflared.
func (s *Supervisor) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.Poll)
	defer ticker.Stop()
	var (
		running *process
		next    time.Time // earliest next start
		backoff = s.cfg.MinBackoff
		failed  bool
	)
	defer func() {
		if running != nil {
			running.stop()
		}
		s.set(Off)
	}()
	for {
		want := s.want.Get()
		if running != nil && want.token != running.token {
			running.stop()
			running, next, backoff, failed = nil, time.Time{}, s.cfg.MinBackoff, false
		}
		exited := func(err error) {
			slog.Warn("cloudflared stopped", "err", err, "retry_in", backoff.String())
			next, failed = time.Now().Add(backoff), true
			backoff = min(2*backoff, s.cfg.MaxBackoff)
			running = nil
		}
		if running != nil {
			select {
			case err := <-running.done:
				if time.Since(running.began) > s.cfg.MaxBackoff {
					backoff = s.cfg.MinBackoff
				}
				exited(err)
			default:
			}
		}
		if want.token == "" {
			next, backoff, failed = time.Time{}, s.cfg.MinBackoff, false
		} else if running == nil && !time.Now().Before(next) {
			p, err := s.start(want.token)
			if err != nil {
				exited(err)
			} else {
				slog.Info("cloudflared started")
				running = p
			}
		}
		switch {
		case want.token == "":
			s.set(Off)
		case running != nil && s.cfg.Ready(ctx):
			failed = false
			s.set(Connected)
		case failed:
			s.set(Failed)
		default:
			s.set(Connecting)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Supervisor) set(state string) {
	now := time.Now().UTC()
	s.mu.Lock()
	if s.status.State != state {
		s.status.State, s.status.Since = state, now
		slog.Info("tunnel state", "state", state)
	}
	s.status.At = now
	st := s.status
	s.mu.Unlock()
	if s.cfg.StatusFile == "" {
		return
	}
	raw, _ := json.Marshal(st) // no unmarshalable field
	if err := settings.WriteFile(s.cfg.StatusFile, raw, 0o644); err != nil {
		slog.Warn("tunnel status not written", "err", err)
	}
}

// Status is the current state.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

// Handler serves /status and /healthz. Healthy means connected, or off on purpose.
func (s *Supervisor) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.Status())
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		// The settings decide, so that a just enabled tunnel is not yet healthy.
		if st := s.Status().State; st != Connected && (st != Off || s.want.Get().token != "") {
			http.Error(w, st, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	return mux
}

// ReadStatus reads a written status; false when there is none or it is old.
func ReadStatus(path string) (Status, bool) {
	var st Status
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &st) != nil || time.Since(st.At) > staleAfter {
		return Status{}, false
	}
	return st, true
}
