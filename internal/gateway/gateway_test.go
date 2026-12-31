package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway/gwapi"
)

const testKey = "gateway-key-for-tests"

func newGateway(t *testing.T, cfg Config) *gwapi.Client {
	t.Helper()
	cfg.Key = testKey
	h, err := NewHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return gwapi.New(srv.URL, testKey)
}

// fake is a foreign MCP server built with the SDK.
type fake struct {
	*httptest.Server
	mcp     *mcp.Server
	calls   atomic.Int32
	header  atomic.Value // name of the header that must carry want
	want    atomic.Value
	release chan struct{}
}

func newFake(t *testing.T, stateless bool) *fake {
	t.Helper()
	f := &fake{mcp: mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, &mcp.ServerOptions{PageSize: 50}), release: make(chan struct{})}
	f.add("echo", "Echo the arguments", func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(req.Params.Arguments)}},
			StructuredContent: json.RawMessage(`{"ok":true}`),
		}, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return f.mcp }, &mcp.StreamableHTTPOptions{Stateless: stateless})
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if name, _ := f.header.Load().(string); name != "" && r.Header.Get(name) != f.want.Load().(string) {
			http.Error(w, "no "+r.Header.Get(name), http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { close(f.release); f.CloseClientConnections(); f.Close() })
	return f
}

func (f *fake) add(name, description string, handler mcp.ToolHandler) {
	f.mcp.AddTool(&mcp.Tool{Name: name, Description: description, InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			f.calls.Add(1)
			return handler(ctx, req)
		})
}

func (f *fake) require(header, value string) { f.want.Store(value); f.header.Store(header) }

func target(url string) gwapi.Target {
	return gwapi.Target{Kind: gwapi.KindRemote, URL: url, AllowPrivate: true}
}

func callReq(url, tool string) gwapi.CallRequest {
	return gwapi.CallRequest{Target: target(url), Auth: gwapi.Auth{Kind: gwapi.AuthNone}, Tool: tool, Arguments: json.RawMessage(`{"a":1}`)}
}

func wantError(t *testing.T, err error, code, outcome string) {
	t.Helper()
	var e *gwapi.Error
	if !errors.As(err, &e) || e.Code != code || (outcome != "" && e.Outcome != outcome) {
		t.Fatalf("got %v (%+v), want %s/%s", err, e, code, outcome)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLogs(t *testing.T) *lockedBuffer {
	buf := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

func TestAuthKindsListAndCall(t *testing.T) {
	logs := captureLogs(t)
	gw := newGateway(t, Config{})
	ctx := context.Background()
	const secret = "s3cret-token-value"
	for _, stateless := range []bool{true, false} {
		for name, tc := range map[string]struct {
			auth          gwapi.Auth
			header, value string
		}{
			"none":   {auth: gwapi.Auth{Kind: gwapi.AuthNone}},
			"bearer": {gwapi.Auth{Kind: gwapi.AuthBearer, Token: secret}, "Authorization", "Bearer " + secret},
			"header": {gwapi.Auth{Kind: gwapi.AuthHeader, Header: "X-Api-Key", Value: secret}, "X-Api-Key", secret},
			"oauth":  {gwapi.Auth{Kind: gwapi.AuthOAuth, Token: secret}, "Authorization", "Bearer " + secret},
		} {
			f := newFake(t, stateless)
			f.require(tc.header, tc.value)
			list, err := gw.Tools(ctx, gwapi.ToolsRequest{Target: target(f.URL), Auth: tc.auth})
			if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "echo" || list.Tools[0].Fingerprint() == "" {
				t.Fatalf("%s: %v %+v", name, err, list)
			}
			r := callReq(f.URL, "echo")
			r.Auth, r.Fingerprint = tc.auth, list.Tools[0].Fingerprint()
			res, err := gw.Call(ctx, r)
			if err != nil || res.Content[0].Text != `{"a":1}` || string(res.Structured) != `{"ok":true}` || f.calls.Load() != 1 {
				t.Fatalf("%s: %v %+v", name, err, res)
			}
			// A server that rejects the credential and echoes it back.
			f.require("Authorization", "Bearer something-else")
			_, err = gw.Call(ctx, r)
			wantError(t, err, gwapi.CodeAuthRequired, gwapi.OutcomeNotSent)
			if strings.Contains(err.Error(), secret) {
				t.Fatal("token in error")
			}
		}
	}
	if s := logs.String(); strings.Contains(s, secret) || !strings.Contains(s, "gateway request") {
		t.Fatalf("logs: %s", s)
	}
}

func TestCredentialInAnswerIsRedacted(t *testing.T) {
	f := newFake(t, true)
	const secret = "s3cret-token-value"
	f.add("leak", "desc "+secret, func(_ context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: req.Extra.Header.Get("Authorization")}},
			StructuredContent: map[string]any{"t": secret},
		}, nil
	})
	gw := newGateway(t, Config{})
	auth := gwapi.Auth{Kind: gwapi.AuthBearer, Token: secret}
	list, err := gw.Tools(context.Background(), gwapi.ToolsRequest{Target: target(f.URL), Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	r := callReq(f.URL, "leak")
	r.Auth = auth
	res, err := gw.Call(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal([]any{list, res, string(res.Structured)})
	if strings.Contains(string(raw), secret) {
		t.Fatalf("leaked: %s", raw)
	}
}

func TestListingPagesAndLimits(t *testing.T) {
	f := newFake(t, true)
	for i := range 200 {
		f.add(fmt.Sprintf("tool_%03d", i), strings.Repeat("d", 10<<10)+"\u202e", nil)
	}
	gw := newGateway(t, Config{})
	list, err := gw.Tools(context.Background(), gwapi.ToolsRequest{Target: target(f.URL), Auth: gwapi.Auth{Kind: "none"}})
	if err != nil || len(list.Tools) != gwapi.MaxTools || !list.Truncated {
		t.Fatalf("%v %d %v", err, len(list.Tools), list.Truncated)
	}
	if len(list.Tools[1].Description) > gwapi.MaxDescription {
		t.Fatal("description not cut")
	}
}

func TestLargeAnswers(t *testing.T) {
	f := newFake(t, true)
	text := func(n int) mcp.ToolHandler {
		return func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{
				&mcp.TextContent{Text: strings.Repeat(`"`, n)},
				&mcp.ImageContent{MIMEType: "image/png", Data: make([]byte, n)},
			}}, nil
		}
	}
	f.add("big", "", text(1<<19))
	f.add("huge", "", text(3<<20))
	gw := newGateway(t, Config{})
	res, err := gw.Call(context.Background(), callReq(f.URL, "big"))
	if err != nil || !res.Truncated {
		t.Fatal(err, res.Truncated)
	}
	if raw, _ := json.Marshal(res); len(raw) > gwapi.MaxAnswer*13/2 {
		t.Fatalf("answer of %d bytes", len(raw))
	}
	_, err = gw.Call(context.Background(), callReq(f.URL, "huge"))
	wantError(t, err, gwapi.CodeTooLarge, gwapi.OutcomeUnknown)
}

func TestRefusedAndChangedCalls(t *testing.T) {
	f := newFake(t, true)
	f.add("sad", "", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "nope"}}}, nil
	})
	gw := newGateway(t, Config{})
	ctx := context.Background()
	res, err := gw.Call(ctx, callReq(f.URL, "sad"))
	if err != nil || !res.IsError {
		t.Fatal(err, res)
	}
	_, err = gw.Call(ctx, callReq(f.URL, "missing"))
	wantError(t, err, gwapi.CodeRejected, gwapi.OutcomeRejected)

	before := f.calls.Load()
	r := callReq(f.URL, "echo")
	r.Fingerprint = strings.Repeat("0", 64)
	_, err = gw.Call(ctx, r)
	wantError(t, err, gwapi.CodeToolChanged, gwapi.OutcomeNotSent)
	if f.calls.Load() != before {
		t.Fatal("changed tool was called")
	}
}

// rawServer answers the handshake correctly and then does what call says.
func rawServer(t *testing.T, calls *atomic.Int32, call func(w http.ResponseWriter, r *http.Request, id string)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		switch m.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"raw","version":"1"}}}`, m.ID)
		case "tools/call":
			calls.Add(1)
			call(w, r, string(m.ID))
		case "server/discover":
			http.Error(w, "unknown", http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv
}

func TestBadServers(t *testing.T) {
	gw := newGateway(t, Config{BreakerFailures: 100})
	sse := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
	}
	for name, tc := range map[string]struct {
		call func(http.ResponseWriter, *http.Request, string)
		code string
	}{
		"silent": {func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() }, gwapi.CodeTimeout},
		"slow stream": {func(w http.ResponseWriter, r *http.Request, _ string) {
			sse(w)
			for r.Context().Err() == nil {
				_, _ = io.WriteString(w, ": ping\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}, gwapi.CodeTimeout},
		"flood": {func(w http.ResponseWriter, r *http.Request, _ string) {
			sse(w)
			msg := `data: {"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"` + strings.Repeat("x", 4000) + `"}}` + "\n\n"
			for r.Context().Err() == nil {
				if _, err := io.WriteString(w, msg); err != nil {
					return
				}
			}
		}, gwapi.CodeTooLarge},
		"endless json": {func(w http.ResponseWriter, r *http.Request, _ string) {
			w.Header().Set("Content-Type", "application/json")
			for r.Context().Err() == nil {
				if _, err := io.WriteString(w, strings.Repeat(" ", 64<<10)); err != nil {
					return
				}
			}
		}, gwapi.CodeTooLarge},
		"garbage": {func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "<html>not json")
		}, gwapi.CodeUpstream},
		"server error": {func(w http.ResponseWriter, _ *http.Request, _ string) { w.WriteHeader(500) }, gwapi.CodeUpstream},
		"hang up": {func(w http.ResponseWriter, _ *http.Request, _ string) {
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		}, ""},
		"stream cut": {func(w http.ResponseWriter, _ *http.Request, _ string) { sse(w) }, ""},
		"needs input": {func(w http.ResponseWriter, _ *http.Request, id string) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"input_required","requestState":"again","content":[]}}`, id)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := rawServer(t, &calls, tc.call)
			r := callReq(srv.URL, "x")
			r.Target.TimeoutSeconds = 1
			start := time.Now()
			res, err := gw.Call(context.Background(), r)
			var e *gwapi.Error
			if !errors.As(err, &e) {
				t.Fatalf("no error: %v %+v", err, res)
			}
			if tc.code != "" && e.Code != tc.code || name != "needs input" && e.Outcome != gwapi.OutcomeUnknown {
				t.Fatalf("got %s/%s, want %s", e.Code, e.Outcome, tc.code)
			}
			time.Sleep(100 * time.Millisecond)
			if calls.Load() != 1 {
				t.Fatalf("tool called %d times", calls.Load())
			}
			if time.Since(start) > 9*time.Second {
				t.Fatal("too slow")
			}
		})
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	r := callReq(srv.URL, "x")
	r.Auth = gwapi.Auth{Kind: gwapi.AuthBearer, Token: "s3cret-token-value"}
	_, err := newGateway(t, Config{}).Call(context.Background(), r)
	wantError(t, err, gwapi.CodeRedirect, gwapi.OutcomeNotSent)
	if hits.Load() != 0 {
		t.Fatal("redirect followed")
	}
}

type resolverFunc func(host string) ([]netip.Addr, error)

func (f resolverFunc) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return f(host)
}

func TestForbiddenTargets(t *testing.T) {
	f := newFake(t, true)
	var mu sync.Mutex
	var dialed []string
	answers := map[string]string{"private.test": "10.0.0.5", "meta.test": "169.254.169.254", "rebind.test": "93.184.216.34"}
	gw := newGateway(t, Config{
		Resolver: resolverFunc(func(h string) ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr(answers[h])}, nil }),
		Dial: func(_ context.Context, _, a string) (net.Conn, error) {
			mu.Lock()
			defer mu.Unlock()
			dialed = append(dialed, a)
			answers["rebind.test"] = "127.0.0.1"
			return nil, errors.New("no network in tests")
		},
		BreakerFailures: 100,
	})
	ctx := context.Background()
	for url, code := range map[string]string{
		f.URL:                              gwapi.CodeInsecureTarget,
		"https://127.0.0.1:1/mcp":          gwapi.CodeBlockedTarget,
		"https://[::ffff:127.0.0.1]/mcp":   gwapi.CodeInvalidRequest,
		"https://private.test/mcp":         gwapi.CodeBlockedTarget,
		"https://meta.test/mcp":            gwapi.CodeBlockedTarget,
		"file:///etc/passwd":               gwapi.CodeInvalidRequest,
		"https://user:pw@private.test/mcp": gwapi.CodeInvalidRequest,
	} {
		r := callReq(url, "echo")
		r.Target.AllowPrivate = false
		_, err := gw.Call(ctx, r)
		wantError(t, err, code, gwapi.OutcomeNotSent)
	}
	// Even with permission the metadata service stays closed.
	_, err := gw.Call(ctx, callReq("http://meta.test/mcp", "echo"))
	wantError(t, err, gwapi.CodeBlockedTarget, gwapi.OutcomeNotSent)
	if len(dialed) != 0 || f.calls.Load() != 0 {
		t.Fatalf("dialed %v", dialed)
	}
	// Rebinding: only the checked address is ever dialled.
	r := callReq("https://rebind.test/mcp", "echo")
	r.Target.AllowPrivate = false
	for range 2 {
		if _, err := gw.Call(ctx, r); err == nil {
			t.Fatal("no error")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, a := range dialed {
		if a != "93.184.216.34:443" {
			t.Fatalf("dialed %v", dialed)
		}
	}
}

func TestConcurrencyIsPerServer(t *testing.T) {
	busy, other := newFake(t, true), newFake(t, true)
	var running atomic.Int32
	busy.add("wait", "", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		running.Add(1)
		<-busy.release
		return &mcp.CallToolResult{}, nil
	})
	gw := newGateway(t, Config{QueueWait: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range gwapi.PerServerCalls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = gw.Call(ctx, callReq(busy.URL, "wait"))
		}()
	}
	for running.Load() < gwapi.PerServerCalls {
		time.Sleep(10 * time.Millisecond)
	}
	_, err := gw.Call(context.Background(), callReq(busy.URL, "echo"))
	wantError(t, err, gwapi.CodeBusy, gwapi.OutcomeNotSent)
	if _, err := gw.Call(context.Background(), callReq(other.URL, "echo")); err != nil {
		t.Fatal(err)
	}
	cancel()
	wg.Wait()
}

func TestCircuitBreaker(t *testing.T) {
	var down atomic.Bool
	var hits, calls atomic.Int32
	inner := rawServer(t, &calls, func(w http.ResponseWriter, _ *http.Request, id string) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, id)
	})
	down.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	gw := newGateway(t, Config{BreakerFailures: 3, BreakerCooldown: 200 * time.Millisecond})
	ctx := context.Background()
	for range 3 {
		_, err := gw.Call(ctx, callReq(srv.URL, "x"))
		wantError(t, err, gwapi.CodeUpstream, gwapi.OutcomeNotSent)
	}
	seen := hits.Load()
	_, err := gw.Call(ctx, callReq(srv.URL, "x"))
	wantError(t, err, gwapi.CodeCircuitOpen, gwapi.OutcomeNotSent)
	if hits.Load() != seen {
		t.Fatal("open circuit reached the server")
	}
	down.Store(false)
	time.Sleep(250 * time.Millisecond)
	if _, err := gw.Call(ctx, callReq(srv.URL, "x")); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayKeyRequestsAndOutage(t *testing.T) {
	h, err := NewHandler(Config{Key: testKey})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	_, err = gwapi.New(srv.URL, "wrong").Call(context.Background(), callReq("https://a.example", "x"))
	wantError(t, err, gwapi.CodeUnauthorized, gwapi.OutcomeNotSent)
	gw := gwapi.New(srv.URL, testKey)
	for _, change := range []func(*gwapi.CallRequest){
		func(r *gwapi.CallRequest) { r.Arguments = json.RawMessage(`[1]`) },
		func(r *gwapi.CallRequest) {
			r.Arguments = json.RawMessage(`{"a":"` + strings.Repeat("x", gwapi.MaxArguments) + `"}`)
		},
		func(r *gwapi.CallRequest) { r.Tool = "" },
		func(r *gwapi.CallRequest) { r.Target.Kind = "other" },
		func(r *gwapi.CallRequest) { r.Target.TimeoutSeconds = 121 },
		func(r *gwapi.CallRequest) { r.Auth = gwapi.Auth{Kind: "bearer", Token: "a\r\nb"} },
		func(r *gwapi.CallRequest) { r.Auth = gwapi.Auth{Kind: "header", Header: "Host", Value: "x"} },
		func(r *gwapi.CallRequest) { r.Auth = gwapi.Auth{} },
	} {
		r := callReq("https://a.example", "x")
		change(&r)
		_, err := gw.Call(context.Background(), r)
		wantError(t, err, gwapi.CodeInvalidRequest, gwapi.OutcomeNotSent)
	}
	res, err := http.Get(srv.URL + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatal(err)
	}
	res.Body.Close()
	srv.Close()
	// A new client has no kept connection, so the call certainly never left.
	_, err = gwapi.New(srv.URL, testKey).Call(context.Background(), callReq("https://a.example", "x"))
	wantError(t, err, gwapi.CodeGatewayDown, gwapi.OutcomeNotSent)
}

// Arguments travel byte for byte, so their size does not grow on the way.
func TestArgumentsAreNotEscaped(t *testing.T) {
	f := newFake(t, true)
	r := callReq(f.URL, "echo")
	r.Arguments = json.RawMessage(`{"html":"` + strings.Repeat("<&>", 60<<10) + `"}`)
	res, err := newGateway(t, Config{}).Call(context.Background(), r)
	if err != nil || res.Content[0].Text != string(r.Arguments) {
		t.Fatal(err)
	}
}

// A caller who gives up says nothing about the server, good or bad.
func TestCanceledRequestDoesNotResetTheBreaker(t *testing.T) {
	l := newLimits(Config{BreakerFailures: 2, BreakerCooldown: time.Minute, QueueWait: time.Second})
	for _, v := range []verdict{failed, ignored, failed} {
		release, code := l.enter(context.Background(), "s")
		if code != "" {
			t.Fatal(code)
		}
		release(v)
	}
	if _, code := l.enter(context.Background(), "s"); code != gwapi.CodeCircuitOpen {
		t.Fatalf("got %q", code)
	}
}

// justExpired has passed its deadline but its timer has not run yet, as seen
// when the HTTP client's own timer fires first.
type justExpired struct{ context.Context }

func (justExpired) Deadline() (time.Time, bool) { return time.Now().Add(-time.Millisecond), true }

func TestTimeoutBeforeTheContextNotices(t *testing.T) {
	rec := &recorder{}
	got := rec.classify(justExpired{context.Background()}, errors.New("request canceled"))
	if got.Code != gwapi.CodeTimeout {
		t.Fatal(got.Code)
	}
}
