package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeState is what the fake Home Assistant has seen since the scenario was
// armed. The counters cover the whole task: switching to the second applier
// starts its own counters and clears nothing.
type fakeState struct {
	Held    bool         `json:"held"`
	Outcome string       `json:"held_outcome,omitempty"` // of the held work result
	Checks  int          `json:"checks"`
	Configs int          `json:"configs"` // asked for after the first reload
	Loads   int          `json:"reload_requests"`
	Results int          `json:"results"`
	Proc    int          `json:"process"` // 0 the first applier, 1 the second
	Procs   [2]procState `json:"processes"`
	Unknown []string     `json:"unknown,omitempty"`
}

// procState is what one applier process did to the target.
type procState struct {
	Writes  map[string]int `json:"writes"`  // per file
	Reloads map[string]int `json:"reloads"` // per domain
}

// fakeHA answers the calls of the applier's Home Assistant verifier, counts them
// together with the writes to the target, and can hold one request so that the
// applier can be killed at exactly that point. It also stands between the
// applier and the Hub, to hold the delivery of a result.
type fakeHA struct {
	target *os.Root
	watch  *watcher
	hub    http.Handler // nil without a Hub to forward to

	mu       sync.Mutex
	st       fakeState
	loaded   map[string]map[string]any // entity ID -> configuration
	holdKind string                    // "check", "reload", "config" or "result"
	holdNth  int
	release  chan struct{}
}

func (f *fakeHA) reset(hold string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.watch.drain(map[string]int{}); err != nil {
		return err
	}
	f.open()
	f.st = fakeState{}
	for i := range f.st.Procs {
		f.st.Procs[i] = procState{Writes: map[string]int{}, Reloads: map[string]int{}}
	}
	// Home Assistant starts with what is on disk; a reset between scenarios is
	// its restart.
	f.loaded = map[string]map[string]any{}
	f.load("automation")
	f.load("script")
	f.holdKind, f.holdNth = "", 0
	if hold != "" {
		kind, nth, _ := strings.Cut(hold, ":")
		n, err := strconv.Atoi(nth)
		if err != nil || n < 1 || (kind != "check" && kind != "reload" && kind != "config" && kind != "result") {
			return fmt.Errorf("unknown stop point %q", hold)
		}
		f.holdKind, f.holdNth = kind, n
	}
	return nil
}

// open releases a held request; the caller holds the lock.
func (f *fakeHA) open() {
	if f.release != nil {
		close(f.release)
		f.release = nil
	}
	f.st.Held = false
}

// drain books the writes seen so far to the running applier; the caller holds
// the lock.
func (f *fakeHA) drain() error { return f.watch.drain(f.st.Procs[f.st.Proc].Writes) }

// arrive counts one request, blocks it if it is the one to be held and says
// whether it was.
func (f *fakeHA) arrive(r *http.Request, kind string, counter *int) bool {
	f.mu.Lock()
	*counter++
	var wait chan struct{}
	if f.holdKind == kind && *counter == f.holdNth {
		f.holdKind = ""
		f.release = make(chan struct{})
		f.st.Held, wait = true, f.release
	}
	f.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-r.Context().Done():
		}
	}
	return wait != nil
}

// reloaded says whether any applier has loaded anything in this scenario.
func (f *fakeHA) reloaded() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.st.Procs[0].Reloads)+len(f.st.Procs[1].Reloads) > 0
}

func (f *fakeHA) routes() http.Handler {
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("POST /api/config/core/check_config", func(w http.ResponseWriter, r *http.Request) {
		f.arrive(r, "check", &f.st.Checks)
		answer(w, map[string]string{"result": "valid"})
	})
	mux.HandleFunc("GET /api/states", func(w http.ResponseWriter, _ *http.Request) { answer(w, f.states()) })
	mux.HandleFunc("GET /api/websocket", f.socket)
	mux.HandleFunc("GET /api/services", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, []any{map[string]any{"domain": "automation", "services": map[string]any{"reload": map[string]any{}}},
			map[string]any{"domain": "script", "services": map[string]any{"reload": map[string]any{}}}})
	})
	mux.HandleFunc("POST /api/services/{domain}/reload", func(w http.ResponseWriter, r *http.Request) {
		// A held reload loads nothing and is not counted: its caller is killed
		// while Home Assistant has not started on it.
		if f.arrive(r, "reload", &f.st.Loads) {
			http.Error(w, "reload held by the test", http.StatusBadGateway)
			return
		}
		f.mu.Lock()
		f.st.Procs[f.st.Proc].Reloads[r.PathValue("domain")]++
		f.load(r.PathValue("domain"))
		f.mu.Unlock()
		answer(w, []any{})
	})
	mux.HandleFunc("GET /api/config", func(w http.ResponseWriter, r *http.Request) {
		// The pre-checks ask as well; only a question after a reload belongs to
		// the confirmation.
		if f.reloaded() {
			f.arrive(r, "config", &f.st.Configs)
		}
		answer(w, map[string]any{"state": "RUNNING"})
	})

	mux.HandleFunc("POST /control/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := f.reset(r.URL.Query().Get("hold")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
	})
	mux.HandleFunc("POST /control/next", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := f.drain(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		f.st.Proc = 1
	})
	if f.hub != nil {
		mux.Handle("/v1/", f.hub)
		mux.HandleFunc("POST /v1/work/{id}/result", f.result)
	}
	mux.HandleFunc("POST /control/release", func(http.ResponseWriter, *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.open()
	})
	mux.HandleFunc("GET /control/state", func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if err := f.drain(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		answer(w, f.st)
	})
	mux.HandleFunc("GET /control/file", func(w http.ResponseWriter, r *http.Request) {
		raw, err := f.target.ReadFile(r.URL.Query().Get("path"))
		if err != nil {
			http.Error(w, "the file cannot be read", http.StatusNotFound)
			return
		}
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("PUT /control/file", func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		// A write of the test itself counts for no applier.
		f.mu.Lock()
		defer f.mu.Unlock()
		if err == nil {
			err = f.drain()
		}
		if err == nil {
			err = f.target.WriteFile(r.URL.Query().Get("path"), raw, 0o644)
		}
		if err == nil {
			err = f.watch.drain(map[string]int{})
		}
		if err != nil {
			http.Error(w, "the file cannot be written", http.StatusInternalServerError)
		}
	})
	// Anything the verifier asks for and this double does not know is recorded:
	// the scenario must fail rather than pass against a wrong imitation.
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		f.unknown(r.Method + " " + r.URL.Path)
		http.NotFound(w, r)
	})
	return mux
}

// result forwards a work result to the Hub unless it is the one to be held. A
// held result is never delivered: its sender is about to be killed.
func (f *fakeHA) result(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, "the request cannot be read", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.st.Results++
	hold := f.holdKind == "result" && f.st.Results == f.holdNth
	var wait chan struct{}
	if hold {
		var body struct {
			Outcome string `json:"outcome"`
		}
		_ = json.Unmarshal(raw, &body)
		f.holdKind, f.release = "", make(chan struct{})
		f.st.Held, f.st.Outcome, wait = true, body.Outcome, f.release
	}
	f.mu.Unlock()
	if hold {
		select {
		case <-wait:
		case <-r.Context().Done():
		}
		http.Error(w, "result held by the test", http.StatusBadGateway)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	f.hub.ServeHTTP(w, r)
}

func (f *fakeHA) unknown(what string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st.Unknown = append(f.st.Unknown, what)
}

func newFakeHA(dir, hubURL string) (*fakeHA, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	watch, err := newWatcher(dir)
	if err != nil {
		return nil, err
	}
	f := &fakeHA{target: root, watch: watch}
	if hubURL != "" {
		u, err := url.Parse(hubURL)
		if err != nil {
			return nil, err
		}
		f.hub = &httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(u) }}
	}
	return f, f.reset("")
}

// cmdFakeHA is the test double of Home Assistant for A13. It runs until killed.
func cmdFakeHA(_ *reporter, args []string) error {
	fl := flag.NewFlagSet("fakeha", flag.ContinueOnError)
	listen := fl.String("listen", ":8123", "adresa")
	target := fl.String("target", "/target", "target directory of the applier")
	hub := fl.String("hub", "http://api:8080", "Hub to which the applier's requests are passed")
	if err := fl.Parse(args); err != nil {
		return err
	}
	f, err := newFakeHA(*target, *hub)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: *listen, Handler: f.routes(), ReadHeaderTimeout: 10 * time.Second}
	defer srv.Shutdown(context.Background())
	return srv.ListenAndServe()
}
