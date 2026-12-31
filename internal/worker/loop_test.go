package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/domain"
)

// hub is a small stand-in for the worker API.
type hub struct {
	mu        sync.Mutex
	queue     []domain.Assignment
	results   []domain.WorkResult
	phases    []string
	claims    int
	failPosts int  // the next n result deliveries answer 503
	cancel    bool // heartbeat answers cancel
	lost      bool // heartbeat answers lease_lost
}

func (h *hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer node-token" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/v1/work/claim":
		h.claims++
		if len(h.queue) == 0 {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		json.NewEncoder(w).Encode(h.queue[0])
		h.queue = h.queue[1:]
	case strings.HasSuffix(r.URL.Path, "/heartbeat"):
		var req domain.HeartbeatRequest
		json.NewDecoder(r.Body).Decode(&req)
		h.phases = append(h.phases, req.Phase)
		if h.lost {
			w.WriteHeader(http.StatusConflict)
			w.Write([]byte(`{"error":{"code":"lease_lost","message":"x"}}`))
			return
		}
		json.NewEncoder(w).Encode(domain.HeartbeatResponse{Cancel: h.cancel})
	case strings.HasSuffix(r.URL.Path, "/result"):
		if h.failPosts > 0 {
			h.failPosts--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var res domain.WorkResult
		json.NewDecoder(r.Body).Decode(&res)
		h.results = append(h.results, res)
		w.Write([]byte(`{}`))
	}
}

func (h *hub) snapshot() ([]domain.WorkResult, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]domain.WorkResult(nil), h.results...), append([]string(nil), h.phases...)
}

func job(op domain.Operation) domain.Assignment {
	return domain.Assignment{TaskID: "t1", LeaseID: "lease-1", Operation: op, Type: domain.TaskHAPropose, Deadline: time.Now().Add(time.Hour)}
}

// runLoop starts a loop with short timings and returns a stop function that
// waits for it to finish.
func runLoop(t *testing.T, h *hub, handler Handler) (stop func()) {
	t.Helper()
	srv := httptest.NewServer(h)
	c, err := NewClient(srv.URL, "node-token")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	l := &Loop{Client: c, Handler: handler, Version: "test", Idle: 5 * time.Millisecond,
		Heartbeat: 10 * time.Millisecond, Lease: time.Second, ApplyGrace: 2 * time.Second}
	go func() { done <- l.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("loop did not stop")
			}
			srv.Close()
		})
	}
	t.Cleanup(stop)
	return stop
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	for range 500 {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestLoopDeliversWithRetryAndPhase(t *testing.T) {
	h := &hub{queue: []domain.Assignment{job(domain.OpPropose)}, failPosts: 2}
	runLoop(t, h, func(ctx context.Context, a *domain.Assignment, r Reporter) domain.WorkResult {
		r.Phase(ctx, "validating")
		time.Sleep(30 * time.Millisecond)
		return domain.WorkResult{Outcome: domain.OutcomeCompleted, Summary: "ok"}
	})
	eventually(t, func() bool { r, _ := h.snapshot(); return len(r) == 1 })
	res, phases := h.snapshot()
	if res[0].LeaseID != "lease-1" || res[0].Outcome != domain.OutcomeCompleted || len(phases) < 2 || phases[len(phases)-1] != "validating" {
		t.Fatalf("%+v %v", res, phases)
	}
}

// waiting blocks until its context ends and reports why.
func waiting(started chan<- struct{}, cause chan<- error) Handler {
	return func(ctx context.Context, a *domain.Assignment, r Reporter) domain.WorkResult {
		started <- struct{}{}
		<-ctx.Done()
		cause <- context.Cause(ctx)
		return domain.WorkResult{Outcome: domain.OutcomeFailed}
	}
}

func TestLoopCancellation(t *testing.T) {
	for name, c := range map[string]struct {
		set     func(h *hub)
		cause   error
		results int
	}{
		"lease lost":       {func(h *hub) { h.lost = true }, ErrLeaseLost, 0},
		"cancelled by hub": {func(h *hub) { h.cancel = true }, ErrCancelled, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := &hub{queue: []domain.Assignment{job(domain.OpPropose)}}
			c.set(h)
			started, cause := make(chan struct{}, 1), make(chan error, 1)
			stop := runLoop(t, h, waiting(started, cause))
			<-started
			if got := <-cause; !errors.Is(got, c.cause) {
				t.Fatal(got)
			}
			time.Sleep(50 * time.Millisecond)
			stop()
			if res, _ := h.snapshot(); len(res) != c.results {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestLoopShutdown(t *testing.T) {
	t.Run("propose is handed back", func(t *testing.T) {
		h := &hub{queue: []domain.Assignment{job(domain.OpPropose), job(domain.OpPropose)}}
		started, cause := make(chan struct{}, 2), make(chan error, 2)
		stop := runLoop(t, h, waiting(started, cause))
		<-started
		stop()
		res, _ := h.snapshot()
		if !errors.Is(<-cause, ErrShutdown) || len(res) != 1 || res[0].Outcome != domain.OutcomeRetry {
			t.Fatalf("%+v", res)
		}
		if h.claims != 1 {
			t.Fatalf("claimed %d times after shutdown", h.claims)
		}
	})
	t.Run("apply is allowed to finish", func(t *testing.T) {
		h := &hub{queue: []domain.Assignment{job(domain.OpApply)}, cancel: true}
		started, release := make(chan struct{}), make(chan struct{})
		stop := runLoop(t, h, func(ctx context.Context, a *domain.Assignment, r Reporter) domain.WorkResult {
			close(started)
			<-release
			if ctx.Err() != nil {
				return domain.WorkResult{Outcome: domain.OutcomeRollbackRequired}
			}
			return domain.WorkResult{Outcome: domain.OutcomeApplied}
		})
		<-started
		go func() { time.Sleep(100 * time.Millisecond); close(release) }()
		stop()
		if res, _ := h.snapshot(); len(res) != 1 || res[0].Outcome != domain.OutcomeApplied {
			t.Fatalf("%+v", res)
		}
	})
}

func TestLoopHandlerPanicDuringApplyReportsNothing(t *testing.T) {
	h := &hub{queue: []domain.Assignment{job(domain.OpApply)}}
	ran := make(chan struct{})
	stop := runLoop(t, h, func(context.Context, *domain.Assignment, Reporter) domain.WorkResult {
		defer close(ran)
		panic("boom")
	})
	<-ran
	stop()
	if res, _ := h.snapshot(); len(res) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestClient(t *testing.T) {
	if _, err := NewClient("ftp://x", "t"); err == nil {
		t.Fatal("bad scheme")
	}
	if _, err := NewClient("http://x", ""); err == nil {
		t.Fatal("no token")
	}
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("token followed a redirect") }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	c, _ := NewClient(srv.URL, "node-token")
	if _, err := c.Claim(context.Background(), domain.ClaimRequest{}); err == nil {
		t.Fatal("redirect accepted")
	}
}

// A node or HA token never goes through a proxy taken from the environment.
func TestNoProxyForTokens(t *testing.T) {
	c, err := NewClient("http://hub:8480", "x")
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewHAVerifier("http://supervisor/core", "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, hc := range []*http.Client{c.http, v.http} {
		if tr, ok := hc.Transport.(*http.Transport); !ok || tr.Proxy != nil {
			t.Fatalf("%#v", hc.Transport)
		}
	}
}
