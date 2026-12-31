// Package bridge turns a local app that speaks MCP over stdio into a
// streamable HTTP server: it runs the program, restarts it when it fails and
// forwards the tool calls of the gateway.
package bridge

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/i18n"
)

// Config says what to run. Zero durations take the defaults.
type Config struct {
	Key     string   // the gateway's bearer token for this app
	Command []string // program and arguments, run without a shell
	Env     []string // environment of the program; HUB_* is removed
	Version string
	Stderr  io.Writer // receives the program's error output, rate limited

	StartTimeout time.Duration // to answer the handshake, 60 s
	CallTimeout  time.Duration // of one forwarded request, 120 s
	PingInterval time.Duration // liveness check of an idle program, 30 s
	PingTimeout  time.Duration // 10 s
	MinBackoff   time.Duration // 1 s
	MaxBackoff   time.Duration // 60 s
}

// Bridge supervises one program.
type Bridge struct {
	cfg     Config
	session atomic.Pointer[mcp.ClientSession]
	starts  atomic.Int32
	slots   chan struct{}
	stderr  io.Writer
	handler http.Handler
	mu      sync.Mutex

	requests sync.Map // request number -> *atomic.Value: why it was refused
	number   atomic.Uint64
}

// New checks the configuration. Run starts the program.
func New(cfg Config) (*Bridge, error) {
	if cfg.Key == "" {
		return nil, errors.New(i18n.T("chybí klíč aplikace"))
	}
	if len(cfg.Command) == 0 || cfg.Command[0] == "" {
		return nil, errors.New(i18n.T("chybí program ke spuštění"))
	}
	for _, d := range []struct {
		value *time.Duration
		def   time.Duration
	}{{&cfg.StartTimeout, time.Minute}, {&cfg.CallTimeout, gwapi.MaxTimeout * time.Second}, {&cfg.PingInterval, 30 * time.Second},
		{&cfg.PingTimeout, 10 * time.Second}, {&cfg.MinBackoff, time.Second}, {&cfg.MaxBackoff, time.Minute}} {
		if *d.value == 0 {
			*d.value = d.def
		}
	}
	if cfg.Stderr == nil {
		cfg.Stderr = os.Stderr
	}
	b := &Bridge{cfg: cfg, slots: make(chan struct{}, gwapi.PerServerCalls), stderr: limitedWriter(cfg.Stderr)}
	b.handler = b.newHandler()
	return b, nil
}

// Ready reports whether the program has answered the handshake and is running.
func (b *Bridge) Ready() bool { return b.session.Load() != nil }

// Starts counts how many times the program was started.
func (b *Bridge) Starts() int { return int(b.starts.Load()) }

// Handler serves the MCP endpoint and GET /healthz.
func (b *Bridge) Handler() http.Handler { return b.handler }

func (b *Bridge) newHandler() http.Handler {
	server := mcp.NewServer(&mcp.Implementation{Name: "family-ai-hub-bridge", Version: b.cfg.Version},
		&mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
	server.AddReceivingMiddleware(b.forward)
	stream := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true, MaxRequestBodyBytes: gwapi.MaxRequest})

	want := sha256.Sum256([]byte("Bearer " + b.cfg.Key))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if !b.Ready() {
			http.Error(w, "program is not running", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		id, why := strconv.FormatUint(b.number.Add(1), 10), &atomic.Value{}
		b.requests.Store(id, why)
		defer b.requests.Delete(id)
		r.Header.Set(requestHeader, id) // in place of anything sent
		stream.ServeHTTP(&marked{ResponseWriter: w, why: why}, r)
	})
	return mux
}

// requestHeader ties a forwarded method to the answer of its HTTP request.
const requestHeader = "Hub-Bridge-Request"

// marked answers a refused request with what only the bridge can say.
type marked struct {
	http.ResponseWriter
	why     *atomic.Value
	written bool
}

func (m *marked) WriteHeader(status int) {
	if reason, ok := m.why.Load().(string); ok {
		m.Header().Set(gwapi.RefusedHeader, reason)
		status = http.StatusServiceUnavailable
	} else {
		m.Header().Del(gwapi.RefusedHeader)
	}
	m.written = true
	m.ResponseWriter.WriteHeader(status)
}

func (m *marked) Write(p []byte) (int, error) {
	if !m.written {
		m.WriteHeader(http.StatusOK)
	}
	return m.ResponseWriter.Write(p)
}

// refuse turns a request away before the program sees it.
func (b *Bridge) refuse(req mcp.Request, reason, message string) error {
	if extra := req.GetExtra(); extra != nil {
		if why, ok := b.requests.Load(extra.Header.Get(requestHeader)); ok {
			why.(*atomic.Value).Store(reason)
		}
	}
	return &jsonrpc.Error{Code: codeRefused, Message: message}
}

// Errors the gateway understands: codeLost means the call may have run.
const (
	codeLost    = -32001
	codeRefused = jsonrpc.CodeInternalError
)

// forward sends the two tool methods to the program. Everything else is answered
// by the SDK server, which offers nothing.
func (b *Bridge) forward(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		var send func(context.Context, *mcp.ClientSession) (mcp.Result, error)
		switch r := req.(type) {
		case *mcp.ListToolsRequest:
			send = func(ctx context.Context, cs *mcp.ClientSession) (mcp.Result, error) {
				params := &mcp.ListToolsParams{}
				if r.Params != nil {
					params.Cursor = r.Params.Cursor
				}
				return cs.ListTools(ctx, params)
			}
		case *mcp.CallToolRequest:
			if r.Params == nil {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "missing parameters"}
			}
			send = func(ctx context.Context, cs *mcp.ClientSession) (mcp.Result, error) {
				args := r.Params.Arguments
				if len(args) == 0 {
					args = json.RawMessage("{}")
				}
				return cs.CallTool(ctx, &mcp.CallToolParams{Name: r.Params.Name, Arguments: args})
			}
		default:
			return next(ctx, method, req)
		}
		select {
		case b.slots <- struct{}{}:
			defer func() { <-b.slots }()
		default:
			return nil, b.refuse(req, gwapi.RefusedBusy, "the app is busy")
		}
		cs := b.session.Load()
		if cs == nil {
			return nil, b.refuse(req, gwapi.RefusedNotRunning, "the program is not running")
		}
		ctx, cancel := context.WithTimeout(ctx, b.cfg.CallTimeout)
		defer cancel()
		res, err := send(ctx, cs)
		if err != nil {
			return nil, forwardError(ctx, err)
		}
		return res, nil
	}
}

// forwardError passes on an error the program itself reported; anything else
// means the answer was lost.
func forwardError(ctx context.Context, err error) error {
	var wire *jsonrpc.Error
	if ctx.Err() == nil && !errors.Is(err, mcp.ErrConnectionClosed) && errors.As(err, &wire) &&
		wire.Code != codeLost && wire.Code != -32004 && wire.Code != -32005 {
		return wire
	}
	slog.Warn("bridge call failed", "err", err)
	return &jsonrpc.Error{Code: codeLost, Message: "no answer from the program"}
}
