package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// Reporter lets a handler tell the Hub about progress.
type Reporter interface {
	// Phase sends a heartbeat carrying phase (e.g. "validating") right away;
	// later heartbeats repeat it.
	Phase(ctx context.Context, phase string)
	// Start asks for permission to make the first write of a deployment. Any
	// error means nothing may be written.
	Start(ctx context.Context) error
}

// Handler runs one assignment. The loop fills WorkResult.LeaseID. A result with
// an empty Outcome is not delivered: the lease expires and the Hub decides.
//
// ctx is cancelled with a cause (context.Cause): ErrLeaseLost, ErrCancelled,
// ErrShutdown or context.DeadlineExceeded. A handler doing apply must finish
// what it has started writing regardless (context.WithoutCancel).
type Handler func(ctx context.Context, a *domain.Assignment, r Reporter) domain.WorkResult

var (
	ErrLeaseLost = errors.New("lease lost")
	ErrCancelled = errors.New("cancelled by requester")
	ErrShutdown  = errors.New("worker shutting down")
)

// Loop runs one assignment at a time.
type Loop struct {
	Client  *Client
	Handler Handler
	Version string
	// Engine is what this worker really does with the content; the Hub gives
	// nothing to a node registered otherwise.
	Engine domain.Engine

	// Zero values mean the defaults.
	Idle       time.Duration // pause between empty claims, 1.5 s ±0.5 s
	Heartbeat  time.Duration // domain.HeartbeatInterval
	Lease      time.Duration // domain.LeaseDuration
	ApplyGrace time.Duration // how long a running apply may finish on shutdown, 2 min

	stats stats
}

type stats struct {
	mu        sync.Mutex
	claims    int64
	errors    int64
	busy      bool
	byOutcome map[domain.Outcome]int64
}

// Run polls until ctx is cancelled. It returns nil on a graceful shutdown.
func (l *Loop) Run(ctx context.Context) error {
	if l.Client == nil || l.Handler == nil {
		return errors.New(i18n.T("worker: chybí klient nebo obsluha"))
	}
	l.defaults()
	backoff := time.Second
	for ctx.Err() == nil {
		sent := time.Now()
		// A claim in flight is allowed to finish: cancelling it could leave a
		// lease assigned that nobody knows about.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		a, err := l.Client.Claim(cctx, domain.ClaimRequest{Version: l.Version, Engine: l.Engine})
		cancel()
		switch {
		case err != nil:
			l.count(func(s *stats) { s.errors++ })
			slog.Warn("claim failed", "err", err, "retry_in", backoff)
			sleep(ctx, jitter(backoff))
			backoff = min(backoff*2, 30*time.Second)
		case a == nil:
			backoff = time.Second
			sleep(ctx, jitter(l.Idle))
		default:
			backoff = time.Second
			l.run(ctx, a, sent)
		}
	}
	return nil
}

func (l *Loop) defaults() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&l.Idle, 1500*time.Millisecond)
	def(&l.Heartbeat, domain.HeartbeatInterval)
	def(&l.Lease, domain.LeaseDuration)
	def(&l.ApplyGrace, 2*time.Minute)
}

// lease is the state shared by the handler, the heartbeat and the delivery.
type lease struct {
	l      *Loop
	a      *domain.Assignment
	cancel context.CancelCauseFunc

	mu    sync.Mutex
	until time.Time // local estimate, independent of the server clock
	phase string
	lost  bool
}

func (s *lease) Phase(ctx context.Context, phase string) {
	s.mu.Lock()
	s.phase = phase
	s.mu.Unlock()
	s.beat(ctx)
}

func (s *lease) Start(ctx context.Context) error {
	return s.l.Client.Start(ctx, s.a.TaskID, s.a.LeaseID)
}

func (s *lease) beat(ctx context.Context) {
	s.mu.Lock()
	phase := s.phase
	s.mu.Unlock()
	sent := time.Now()
	hctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), min(requestTimeout, s.l.Lease/2))
	defer cancel()
	res, err := s.l.Client.Heartbeat(hctx, s.a.TaskID, domain.HeartbeatRequest{LeaseID: s.a.LeaseID, Phase: phase})
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case errors.Is(err, domain.ErrLeaseLost):
		s.lost = true
		s.cancel(ErrLeaseLost)
	case err != nil:
		slog.Warn("heartbeat failed", "task", s.a.TaskID, "err", err)
		// Without a confirmed lease someone else may already run the job.
		if time.Now().After(s.until) {
			s.lost = true
			s.cancel(ErrLeaseLost)
		}
	default:
		s.until = sent.Add(s.l.Lease)
		if res.Cancel && s.a.Operation != domain.OpApply {
			s.cancel(ErrCancelled)
		}
	}
}

func (l *Loop) run(parent context.Context, a *domain.Assignment, claimed time.Time) {
	l.count(func(s *stats) { s.claims++; s.busy = true })
	defer l.count(func(s *stats) { s.busy = false })

	// Detached from the process context: shutdown is handled below, per operation.
	base, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	defer cancel(nil)
	ctx := context.Context(base)
	if !a.Deadline.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(base, a.Deadline)
		defer stop()
	}
	s := &lease{l: l, a: a, cancel: cancel, until: claimed.Add(l.Lease)}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { // heartbeat
		defer wg.Done()
		t := time.NewTicker(l.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				s.beat(ctx)
			}
		}
	}()
	go func() { // shutdown
		defer wg.Done()
		select {
		case <-done:
			return
		case <-parent.Done():
		}
		if a.Operation == domain.OpApply {
			select {
			case <-done:
				return
			case <-time.After(l.ApplyGrace):
			}
		}
		cancel(ErrShutdown)
	}()

	res := safeHandle(ctx, l.Handler, a, s)
	cause := context.Cause(ctx)
	close(done)
	wg.Wait()

	res.LeaseID = a.LeaseID
	finished := res.Outcome == domain.OutcomeProposal || res.Outcome == domain.OutcomeCompleted
	switch {
	case errors.Is(cause, ErrShutdown) && a.Operation == domain.OpPropose && !finished:
		res = domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeRetry}
	case errors.Is(cause, ErrCancelled):
		res = domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeFailed, ErrorCode: "cancelled", ErrorMessage: i18n.T("Úkol byl zrušen.")}
	}
	s.mu.Lock()
	lost, until := s.lost, s.until
	s.mu.Unlock()
	if lost && a.Operation == domain.OpPropose {
		slog.Warn("lease lost, result dropped", "task", a.TaskID)
		return
	}
	if res.Outcome == "" {
		return
	}
	l.deliver(context.WithoutCancel(parent), a.TaskID, res, until)
}

// deliver repeats the delivery until the lease ends. The Hub answers a repeated
// identical result of the same lease with success, so repeating is safe.
func (l *Loop) deliver(ctx context.Context, taskID string, res domain.WorkResult, until time.Time) {
	backoff := min(500*time.Millisecond, l.Lease/20)
	for {
		rctx, cancel := context.WithTimeout(ctx, requestTimeout)
		err := l.Client.Result(rctx, taskID, res)
		cancel()
		if err == nil {
			l.count(func(s *stats) {
				if s.byOutcome == nil {
					s.byOutcome = map[domain.Outcome]int64{}
				}
				s.byOutcome[res.Outcome]++
			})
			slog.Info("result delivered", "task", taskID, "outcome", res.Outcome)
			return
		}
		l.count(func(s *stats) { s.errors++ })
		if permanent(err) || time.Now().After(until) {
			slog.Error("result not delivered", "task", taskID, "outcome", res.Outcome, "err", err)
			return
		}
		sleep(ctx, jitter(backoff))
		backoff = min(backoff*2, 5*time.Second)
	}
}

// safeHandle turns a panic into "no result", so that an interrupted apply is
// reconciled by the next claim instead of being reported as something it is not.
func safeHandle(ctx context.Context, h Handler, a *domain.Assignment, r Reporter) (res domain.WorkResult) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("handler panic", "task", a.TaskID, "panic", fmt.Sprintf("%T", p))
			res = domain.WorkResult{}
			if a.Operation == domain.OpPropose {
				res = domain.WorkResult{Outcome: domain.OutcomeFailed, ErrorCode: "internal", ErrorMessage: i18n.T("Zpracování selhalo.")}
			}
		}
	}()
	return h(ctx, a, r)
}

func (l *Loop) count(f func(*stats)) {
	l.stats.mu.Lock()
	defer l.stats.mu.Unlock()
	f(&l.stats)
}

// WriteMetrics writes Prometheus text describing this loop.
func (l *Loop) WriteMetrics(w io.Writer) {
	l.stats.mu.Lock()
	defer l.stats.mu.Unlock()
	busy := 0
	if l.stats.busy {
		busy = 1
	}
	fmt.Fprintf(w, "hub_worker_busy %d\nhub_worker_claimed_total %d\nhub_worker_errors_total %d\n", busy, l.stats.claims, l.stats.errors)
	for _, outcome := range slices.Sorted(maps.Keys(l.stats.byOutcome)) {
		fmt.Fprintf(w, "hub_worker_results_total{outcome=%q} %d\n", outcome, l.stats.byOutcome[outcome])
	}
}

// jitter returns d changed by up to a third in either direction.
func jitter(d time.Duration) time.Duration {
	if d < 3 {
		return d
	}
	return d*2/3 + rand.N(d*2/3)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
