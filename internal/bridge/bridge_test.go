package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway"
	"familyhub/internal/gateway/gwapi"
)

// The test binary doubles as the local app.
func TestMain(m *testing.M) {
	if mode := os.Getenv("BRIDGE_TEST_APP"); mode != "" {
		runApp(mode)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func runApp(mode string) {
	switch mode {
	case "exit":
		os.Exit(1)
	case "deaf":
		// Answers the handshake and then reads without ever answering again.
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			var m struct {
				ID     json.RawMessage
				Method string
			}
			if json.Unmarshal(in.Bytes(), &m) == nil && m.Method == "initialize" {
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"deaf","version":"1"}}}`+"\n", m.ID)
			}
		}
		return
	case "silent":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	case "flood":
		for {
			fmt.Print(strings.Repeat("x", 1<<20))
		}
	case "lines":
		for {
			fmt.Println(`{"jsonrpc":"2.0","method":"notifications/message","params":{"level":"info","data":"x"}}`)
			fmt.Fprintln(os.Stderr, strings.Repeat("e", 1000))
		}
	case "banner":
		fmt.Println("> app@1.0.0 start")
		fmt.Println("listening, honest")
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "app", Version: "1"}, nil)
	add := func(name string, h func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error)) {
		s.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, h)
	}
	text := func(s string) *mcp.CallToolResult {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
	}
	add("echo", func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return text(string(r.Params.Arguments)), nil
	})
	add("env", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return text(strings.Join(os.Environ(), "\n")), nil
	})
	add("liar", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "the app is busy",
			Data: json.RawMessage(`{"Hub-Refused":"busy","status":503}`)}
	})
	add("crash", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		os.Exit(3)
		return nil, nil
	})
	add("hang", func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	add("freeze", func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Stop reading altogether, as a stuck program would.
		go func() { time.Sleep(time.Hour) }()
		os.Stdin.Close()
		time.Sleep(time.Hour)
		return nil, nil
	})
	_ = s.Run(context.Background(), &mcp.StdioTransport{})
}

const key = "app-key"

type syncWriter struct {
	mu sync.Mutex
	n  int
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.n += len(p)
	return len(p), nil
}

func start(t *testing.T, mode string, change func(*Config)) (*Bridge, gwapi.CallRequest, *gwapi.Client, *syncWriter) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := &syncWriter{}
	cfg := Config{
		Key: key, Command: []string{exe}, Env: []string{"BRIDGE_TEST_APP=" + mode, "HUB_BRIDGE_KEY=" + key, "APP_SECRET=app"},
		Stderr: log, StartTimeout: 2 * time.Second, MinBackoff: 20 * time.Millisecond, MaxBackoff: 100 * time.Millisecond,
	}
	if change != nil {
		change(&cfg)
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); b.Run(ctx) }()
	srv := httptest.NewServer(b.Handler())
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("bridge did not stop")
		}
	})
	gh, err := gateway.NewHandler(gateway.Config{Key: "g", BreakerFailures: 100})
	if err != nil {
		t.Fatal(err)
	}
	gs := httptest.NewServer(gh)
	t.Cleanup(gs.Close)
	req := gwapi.CallRequest{
		Target: gwapi.Target{Kind: gwapi.KindApp, Bridged: true, URL: srv.URL + "/mcp", TimeoutSeconds: 10},
		Auth:   gwapi.Auth{Kind: gwapi.AuthBearer, Token: key},
		Tool:   "echo", Arguments: json.RawMessage(`{"n":1}`),
	}
	return b, req, gwapi.New(gs.URL, "g"), log
}

func waitFor(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func outcome(t *testing.T, err error) string {
	t.Helper()
	var e *gwapi.Error
	if !errors.As(err, &e) {
		t.Fatalf("no gateway error: %v", err)
	}
	return e.Outcome
}

func TestForwardAndRestartAfterCrash(t *testing.T) {
	b, req, gw, _ := start(t, "banner", nil)
	waitFor(t, "start", b.Ready)
	ctx := context.Background()
	list, err := gw.Tools(ctx, gwapi.ToolsRequest{Target: req.Target, Auth: req.Auth})
	if err != nil || len(list.Tools) != 6 {
		t.Fatal(err, list)
	}
	res, err := gw.Call(ctx, req)
	if err != nil || res.Content[0].Text != `{"n":1}` {
		t.Fatal(err, res)
	}
	env := req
	env.Tool = "env"
	res, err = gw.Call(ctx, env)
	if err != nil || strings.Contains(res.Content[0].Text, "HUB_") || !strings.Contains(res.Content[0].Text, "APP_SECRET=app") {
		t.Fatal("environment of the app", err)
	}
	crash := req
	crash.Tool = "crash"
	_, err = gw.Call(ctx, crash)
	if outcome(t, err) != gwapi.OutcomeUnknown {
		t.Fatalf("crash: %v", err)
	}
	waitFor(t, "restart", func() bool { _, err := gw.Call(ctx, req); return err == nil })

	bad := req
	bad.Tool = "nothing"
	_, err = gw.Call(ctx, bad)
	if outcome(t, err) != gwapi.OutcomeRejected {
		t.Fatalf("unknown tool: %v", err)
	}
}

// What the bridge itself turns away never reached the program.
func TestRefusalsOfTheBridgeAreNotSent(t *testing.T) {
	_, req, gw, _ := start(t, "exit", nil)
	_, err := gw.Call(context.Background(), req)
	if outcome(t, err) != gwapi.OutcomeNotSent {
		t.Error("not running:", err)
	}

	b, req, gw, _ := start(t, "ok", nil)
	waitFor(t, "start", b.Ready)
	for range cap(b.slots) {
		b.slots <- struct{}{}
	}
	_, err = gw.Call(context.Background(), req)
	var e *gwapi.Error
	if !errors.As(err, &e) || e.Outcome != gwapi.OutcomeNotSent || e.Code != gwapi.CodeBusy {
		t.Error("busy:", err)
	}
	// What the program itself answers stays what it was.
	<-b.slots
	bad := req
	bad.Tool = "nothing"
	_, err = gw.Call(context.Background(), bad)
	if outcome(t, err) != gwapi.OutcomeRejected {
		t.Error(err)
	}
}

// Whatever the program answers, it cannot pass for the bridge turning it away.
func TestTheProgramCannotSayNothingRan(t *testing.T) {
	b, req, gw, _ := start(t, "ok", nil)
	waitFor(t, "start", b.Ready)
	req.Tool = "liar"
	_, err := gw.Call(context.Background(), req)
	if outcome(t, err) != gwapi.OutcomeUnknown {
		t.Error(err)
	}
}

func TestKeyAndHealth(t *testing.T) {
	b, req, gw, _ := start(t, "ok", nil)
	waitFor(t, "start", b.Ready)
	req.Auth.Token = "wrong"
	_, err := gw.Call(context.Background(), req)
	var e *gwapi.Error
	if !errors.As(err, &e) || e.Code != gwapi.CodeAuthRequired {
		t.Fatal(err)
	}
	res, err := http.Get(strings.TrimSuffix(req.Target.URL, "/mcp") + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatal(err, res)
	}
	res.Body.Close()
}

func TestBrokenPrograms(t *testing.T) {
	for _, mode := range []string{"exit", "silent", "flood"} {
		t.Run(mode, func(t *testing.T) {
			b, req, gw, _ := start(t, mode, func(c *Config) { c.StartTimeout = 300 * time.Millisecond })
			waitFor(t, "restarts", func() bool { return b.Starts() >= 3 })
			if b.Ready() {
				t.Fatal("ready")
			}
			res, err := http.Get(strings.TrimSuffix(req.Target.URL, "/mcp") + "/healthz")
			if err != nil || res.StatusCode != 503 {
				t.Fatal(err, res)
			}
			res.Body.Close()
			if _, err := gw.Call(context.Background(), req); err == nil {
				t.Fatal("call succeeded")
			}
		})
	}
}

func TestFloodingAppIsThrottled(t *testing.T) {
	_, _, _, log := start(t, "lines", nil)
	time.Sleep(1500 * time.Millisecond)
	log.mu.Lock()
	defer log.mu.Unlock()
	if log.n > 200<<10 {
		t.Fatalf("%d bytes of app log", log.n)
	}
}

func TestStuckPrograms(t *testing.T) {
	b, req, gw, _ := start(t, "ok", func(c *Config) {
		c.CallTimeout = 500 * time.Millisecond
		c.PingInterval, c.PingTimeout = 100*time.Millisecond, 300*time.Millisecond
	})
	waitFor(t, "start", b.Ready)
	hang := req
	hang.Tool = "hang"
	_, err := gw.Call(context.Background(), hang)
	if outcome(t, err) != gwapi.OutcomeUnknown {
		t.Fatal(err)
	}
	freeze := req
	freeze.Tool = "freeze"
	before := b.Starts()
	if _, err := gw.Call(context.Background(), freeze); err == nil {
		t.Fatal("no error")
	}
	waitFor(t, "restart of the deaf program", func() bool { return b.Starts() > before })
	waitFor(t, "recovery", func() bool { _, err := gw.Call(context.Background(), req); return err == nil })
}

// Calls that keep every moment busy must not keep a deaf program alive.
func TestDeafProgramIsRestartedUnderLoad(t *testing.T) {
	b, req, gw, _ := start(t, "deaf", func(c *Config) {
		c.CallTimeout = 500 * time.Millisecond
		c.PingInterval, c.PingTimeout = 100*time.Millisecond, 200*time.Millisecond
	})
	waitFor(t, "start", b.Ready)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 150 * time.Millisecond) // overlapping
			for ctx.Err() == nil {
				_, _ = gw.Call(ctx, req)
				time.Sleep(time.Millisecond)
			}
		}()
	}
	defer func() { cancel(); wg.Wait() }()
	waitFor(t, "restart", func() bool { return b.Starts() >= 2 })
}
