package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/netguard"
)

const (
	// Bytes read from a server: one answer, and all answers of one operation,
	// handshake and notifications included. A call reads the listing first.
	listAnswer  = 1 << 20
	callAnswer  = 2 << 20
	otherAnswer = 256 << 10
	listBudget  = 2 << 20
	callBudget  = 4 << 20
	// Shape of one answer, checked before it is decoded.
	maxValues = 50_000
	maxDepth  = 64
	// Requests of the server the client answers during one operation.
	maxReplies = 8
	maxPages   = 64
)

// recorder adds the credential and remembers what happened on the wire, so the
// failure can be told apart without reading the server's texts.
type recorder struct {
	next   http.RoundTripper
	origin string
	header string
	value  string

	sent, status          atomic.Int32 // tools/call written; status of the last POST
	callStatus            atomic.Int32
	blocked, plain, large atomic.Bool
	// bridge: the Hub's bridge answers for the server; turnedAway is what its bridge said
	// about the call, which then never reached the program.
	bridge       bool
	turnedAway   atomic.Value
	noConnection atomic.Bool

	flooded atomic.Bool
	replies atomic.Int32
	cancel  context.CancelFunc
}

var errFlooded = errors.New("gateway: too many requests of the server")

func (rec *recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if rec.header != "" && netguard.Origin(r.URL) == rec.origin {
		r.Header.Set(rec.header, rec.value)
	}
	method, answer := "", otherAnswer
	if r.Method == http.MethodPost && r.GetBody != nil {
		if body, err := r.GetBody(); err == nil {
			var m struct{ Method string }
			raw, _ := io.ReadAll(body) // our own request, bounded by MaxRequest
			if json.Unmarshal(raw, &m) == nil {
				method = m.Method
			}
		}
		// A POST without a method answers a request of the server.
		if method == "" && rec.replies.Add(1) > maxReplies {
			rec.flooded.Store(true)
			rec.cancel()
			return nil, errFlooded
		}
	}
	isCall := method == "tools/call"
	switch method {
	case "tools/list":
		answer = listAnswer
	case "tools/call":
		answer = callAnswer
	}
	if isCall {
		rec.sent.Add(1)
	}
	res, err := rec.next.RoundTrip(r)
	if err != nil {
		rec.note(err)
		if isCall && (errors.Is(err, netguard.ErrBlocked) || errors.Is(err, netguard.ErrResolve) ||
			errors.Is(err, netguard.ErrDial) || errors.Is(err, netguard.ErrInsecure)) {
			rec.sent.Add(-1)
		}
		return nil, err
	}
	if r.Method == http.MethodPost {
		rec.status.Store(int32(res.StatusCode))
		if isCall {
			rec.callStatus.Store(int32(res.StatusCode))
		}
		if rec.bridge && res.StatusCode == http.StatusServiceUnavailable {
			// Only its own two words; anything else may have run.
			if reason := res.Header.Get(gwapi.RefusedHeader); reason == gwapi.RefusedBusy || reason == gwapi.RefusedNotRunning {
				rec.turnedAway.Store(reason)
				if isCall {
					rec.sent.Add(-1)
				}
			}
		}
	}
	res.Body = &watchedBody{ReadCloser: res.Body, rec: rec, left: answer,
		shape: netguard.JSONLimit{MaxValues: maxValues, MaxDepth: maxDepth}}
	return res, nil
}

func (rec *recorder) note(err error) {
	switch {
	case errors.Is(err, netguard.ErrBlocked):
		rec.blocked.Store(true)
	case errors.Is(err, netguard.ErrInsecure):
		rec.plain.Store(true)
	case errors.Is(err, netguard.ErrTooLarge):
		rec.large.Store(true)
	case errors.Is(err, netguard.ErrResolve), errors.Is(err, netguard.ErrDial):
		rec.noConnection.Store(true)
	}
}

type watchedBody struct {
	io.ReadCloser
	rec   *recorder
	left  int
	shape netguard.JSONLimit
}

// Read stops an answer that is too long or too intricate before it is decoded.
func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.left -= n
		if b.left < 0 || !b.shape.Allow(p[:n]) {
			n, err = 0, netguard.ErrTooLarge
		}
	}
	if err != nil {
		b.rec.note(err)
	}
	return n, err
}

// outcome says whether a failed tool call may have run.
func (rec *recorder) outcome() string {
	if rec.sent.Load() == 0 || refused(rec.callStatus.Load()) {
		return gwapi.OutcomeNotSent
	}
	return gwapi.OutcomeUnknown
}

// refused reports a status a server answers with instead of doing anything.
// After any other, a redirect or a time-out included, the tool may have run.
func refused(status int32) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusTooManyRequests:
		return true
	}
	return false
}

// provesRefusal reports a protocol error that is given before a tool starts:
// the request could not be read, or named no such method, tool or arguments.
// Any other may come from a tool that has already done its work.
func provesRefusal(code int64) bool {
	switch code {
	case jsonrpc.CodeParseError, jsonrpc.CodeInvalidRequest, jsonrpc.CodeMethodNotFound, jsonrpc.CodeInvalidParams:
		return true
	}
	return false
}

// classify turns an error of the SDK into a code. The error text is dropped: it
// may quote the server.
func (rec *recorder) classify(ctx context.Context, err error) *gwapi.Error {
	var wire *jsonrpc.Error
	status, code, outcome := rec.status.Load(), gwapi.CodeUpstream, rec.outcome()
	reason, _ := rec.turnedAway.Load().(string)
	switch {
	case reason == gwapi.RefusedBusy:
		code = gwapi.CodeBusy
	case reason != "":
		code = gwapi.CodeUnreachable
	case rec.flooded.Load():
		code = gwapi.CodeUpstream
	case rec.blocked.Load():
		code = gwapi.CodeBlockedTarget
	case rec.plain.Load():
		code = gwapi.CodeInsecureTarget
	case rec.large.Load():
		code = gwapi.CodeTooLarge
	case errors.Is(ctx.Err(), context.DeadlineExceeded), expired(ctx):
		code = gwapi.CodeTimeout
	case ctx.Err() != nil:
		code = gwapi.CodeCanceled
	case status == http.StatusUnauthorized:
		code = gwapi.CodeAuthRequired
	case status == http.StatusForbidden:
		code = gwapi.CodeForbidden
	case status >= 300 && status < 400:
		code = gwapi.CodeRedirect
	case rec.noConnection.Load():
		code = gwapi.CodeUnreachable
	case rec.sent.Load() > 0 && status < 500 && !errors.Is(err, mcp.ErrConnectionClosed) &&
		errors.As(err, &wire) && !madeByTransport(wire.Code):
		code = gwapi.CodeRejected
		if call := rec.callStatus.Load(); provesRefusal(wire.Code) && (call < 300 || call == http.StatusBadRequest || refused(call)) {
			outcome = gwapi.OutcomeRejected
		}
	}
	return failure(code, outcome)
}

// expired reports a passed deadline even before the context says so: the HTTP
// client has its own timer for the same moment and may be first.
func expired(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// madeByTransport recognises the errors the SDK invents when the connection, not
// the server, failed: unknown, closing and rejected by transport.
func madeByTransport(code int64) bool { return code == -32001 || code == -32004 || code == -32005 }

// judge says what a result means for the circuit breaker. A bad credential of
// one member or a refused call must not close the server to others.
func judge(e *gwapi.Error) verdict {
	if e == nil {
		return healthy
	}
	switch e.Code {
	case gwapi.CodeTimeout, gwapi.CodeUnreachable, gwapi.CodeUpstream, gwapi.CodeTooLarge:
		return failed
	case gwapi.CodeCanceled, gwapi.CodeBusy, gwapi.CodeBlockedTarget, gwapi.CodeInsecureTarget:
		return ignored
	}
	return healthy
}

// credential returns the header of the request and the secret to hide in answers.
func credential(a gwapi.Auth) (header, value, secret string, ok bool) {
	switch a.Kind {
	case gwapi.AuthNone:
		return "", "", "", true
	case gwapi.AuthBearer, gwapi.AuthOAuth:
		return "Authorization", "Bearer " + a.Token, a.Token, headerValue(a.Token)
	case gwapi.AuthHeader:
		name := http.CanonicalHeaderKey(a.Header)
		if !headerName(name) || !headerValue(a.Value) {
			return "", "", "", false
		}
		return name, a.Value, a.Value, true
	}
	return "", "", "", false
}

func headerValue(v string) bool {
	return v != "" && len(v) <= 16<<10 && !strings.ContainsFunc(v, func(r rune) bool { return r != '\t' && (r < ' ' || r > '~') })
}

func headerName(name string) bool {
	switch name {
	case "Host", "Content-Length", "Content-Type", "Content-Encoding", "Accept", "Accept-Encoding",
		"Connection", "Transfer-Encoding", "Upgrade", "Te", "Trailer", "Expect", "Keep-Alive", "Last-Event-Id":
		return false
	}
	return name != "" && len(name) <= 128 && !strings.HasPrefix(name, "Mcp-") && !strings.HasPrefix(name, "Proxy-") &&
		!strings.ContainsFunc(name, func(r rune) bool {
			return !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
		})
}

// session runs one operation against the server: connect, do, close.
func (g *gateway) session(ctx context.Context, t gwapi.Target, a gwapi.Auth, budget int64,
	do func(context.Context, *mcp.ClientSession, *recorder, *redactor) *gwapi.Error,
) (string, *gwapi.Error) {
	tg, fail := g.target(t)
	if fail != nil {
		return "", fail
	}
	host := tg.url.Host
	header, value, secret, ok := credential(a)
	if !ok {
		return host, failure(gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent)
	}
	release, code := g.limits.enter(ctx, tg.key)
	if code != "" {
		return host, failure(code, gwapi.OutcomeNotSent)
	}
	result := ignored
	defer func() { release(result) }()

	ctx, cancel := context.WithTimeout(ctx, tg.timeout)
	defer cancel()
	client := tg.policy.Client(tg.timeout, budget)
	defer client.CloseIdleConnections()
	rec := &recorder{next: client.Transport, origin: netguard.Origin(tg.url), header: header, value: value,
		cancel: cancel, bridge: tg.Bridged}
	client.Transport = rec

	mc := mcp.NewClient(&mcp.Implementation{Name: "family-ai-hub", Version: g.cfg.Version}, &mcp.ClientOptions{
		// Offer nothing to the server, and never send a call a second time.
		Capabilities:   &mcp.ClientCapabilities{},
		MultiRoundTrip: &mcp.MultiRoundTripOptions{Disabled: true},
	})
	cs, err := mc.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint: tg.URL, HTTPClient: client, MaxRetries: -1, DisableStandaloneSSE: true, MaxEventSize: callAnswer,
	}, nil)
	if err != nil {
		fail = rec.classify(ctx, err)
	} else {
		defer cs.Close()
		fail = do(ctx, cs, rec, newRedactor(secret))
	}
	result = judge(fail)
	return host, fail
}

func (g *gateway) tools(ctx context.Context, r gwapi.ToolsRequest) (any, string, *gwapi.Error) {
	var out *gwapi.ToolsResponse
	host, fail := g.session(ctx, r.Target, r.Auth, listBudget,
		func(ctx context.Context, cs *mcp.ClientSession, rec *recorder, secret *redactor) *gwapi.Error {
			list, err := listTools(ctx, cs, secret)
			if err != nil {
				return rec.classify(ctx, err)
			}
			out = list
			return nil
		})
	return out, host, fail
}

func (g *gateway) call(ctx context.Context, r gwapi.CallRequest) (any, string, *gwapi.Error) {
	args := bytes.TrimSpace(r.Arguments)
	if len(args) == 0 {
		args = []byte("{}")
	}
	if r.Tool == "" || len(r.Tool) > 128 || len(args) > gwapi.MaxArguments || args[0] != '{' || !json.Valid(args) {
		return nil, "", failure(gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent)
	}
	var out *gwapi.CallResponse
	host, fail := g.session(ctx, r.Target, r.Auth, callBudget,
		func(ctx context.Context, cs *mcp.ClientSession, rec *recorder, secret *redactor) *gwapi.Error {
			if r.Fingerprint != "" {
				list, err := listTools(ctx, cs, secret)
				if err != nil {
					return rec.classify(ctx, err)
				}
				if !matches(list, r.Tool, r.Fingerprint) {
					return failure(gwapi.CodeToolChanged, gwapi.OutcomeNotSent)
				}
			}
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: r.Tool, Arguments: json.RawMessage(args)})
			switch {
			case err != nil:
				return rec.classify(ctx, err)
			case res.NeedsInput():
				return failure(gwapi.CodeNeedsInput, gwapi.OutcomeUnknown)
			}
			out = normalise(res, secret)
			return nil
		})
	return out, host, fail
}
