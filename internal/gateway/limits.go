package gateway

import (
	"context"
	"strings"
	"sync"
	"time"

	"familyhub/internal/gateway/gwapi"
)

// maxOperations bounds the memory of the whole gateway: every operation takes
// one slot before it starts, so a shortage is reported before anything is sent,
// and holds at most one answer of callAnswer bytes at a time. With
// gwapi.PerServerCalls slots per server, tool and sign-in calls together, one
// server holds at most a third of them.
const maxOperations = 12

// signInKey marks the limits of the sign-in calls of a server.
const signInKey = "|oauth"

// limits keeps one slow or broken server from affecting the others: a few
// requests at once per server and a circuit breaker.
type limits struct {
	cfg Config
	all chan struct{}

	mu      sync.Mutex
	servers map[string]*server
}

type server struct {
	slots     chan struct{}
	failures  int
	openUntil time.Time
	probing   bool
}

func newLimits(cfg Config) *limits {
	return &limits{cfg: cfg, all: make(chan struct{}, maxOperations), servers: map[string]*server{}}
}

func (l *limits) server(key string) *server {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.servers[key]
	if s == nil {
		// The breaker of the sign-in calls is their own, the slots are not.
		base, signIn := strings.CutSuffix(key, signInKey)
		slots := make(chan struct{}, gwapi.PerServerCalls)
		if signIn {
			if tools := l.servers[base]; tools != nil {
				slots = tools.slots
			} else {
				l.servers[base] = &server{slots: slots}
			}
		} else if signer := l.servers[base+signInKey]; signer != nil {
			slots = signer.slots
		}
		s = &server{slots: slots}
		l.servers[key] = s
	}
	return s
}

// verdict is what one request says about the health of a server.
type verdict int

const (
	healthy verdict = iota
	failed
	ignored // the caller gave up, or nothing was asked of the server
)

// enter takes a slot. The returned function gives it back and tells the breaker
// how it went.
func (l *limits) enter(ctx context.Context, key string) (func(verdict), string) {
	s := l.server(key)
	wait, cancel := context.WithTimeout(ctx, l.cfg.QueueWait)
	defer cancel()
	select {
	case s.slots <- struct{}{}:
	case <-wait.Done():
		return nil, gwapi.CodeBusy
	}
	select {
	case l.all <- struct{}{}:
	case <-wait.Done():
		<-s.slots
		return nil, gwapi.CodeBusy
	}
	l.mu.Lock()
	open := s.failures >= l.cfg.BreakerFailures
	// After the cooldown exactly one request tries the server again.
	probe := open && !s.probing && time.Now().After(s.openUntil)
	if probe {
		s.probing = true
	}
	l.mu.Unlock()
	if open && !probe {
		<-l.all
		<-s.slots
		return nil, gwapi.CodeCircuitOpen
	}
	return func(v verdict) {
		l.mu.Lock()
		if probe {
			s.probing = false
		}
		switch v {
		case failed:
			s.failures++
			s.openUntil = time.Now().Add(l.cfg.BreakerCooldown)
		case healthy:
			s.failures = 0
		}
		l.mu.Unlock()
		<-l.all
		<-s.slots
	}, ""
}
