package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"familyhub/internal/gateway/gwapi"

	"familyhub/internal/invisible"
)

// hostile is a server that writes whatever it likes. list and call return the
// result object of the answer.
func hostile(t *testing.T, list, call string, stream func(w http.ResponseWriter, r *http.Request), posts *atomic.Int32) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			return
		}
		var m struct {
			ID     json.RawMessage
			Method string
		}
		_ = json.NewDecoder(r.Body).Decode(&m)
		if posts != nil {
			posts.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		reply := func(result string) {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, m.ID, result)
		}
		switch {
		case m.Method == "initialize":
			reply(`{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"raw","version":"1"}}`)
		case m.Method == "tools/list":
			reply(list)
		case m.Method == "tools/call" && stream != nil:
			r.Header.Set("X-Id", string(m.ID))
			stream(w, r)
		case m.Method == "tools/call":
			reply(call)
		case m.Method == "server/discover":
			http.Error(w, "unknown", http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func peakHeap(f func()) uint64 {
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	max := base.HeapAlloc
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			runtime.ReadMemStats(&m)
			if m.HeapAlloc > max {
				max = m.HeapAlloc
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	return (max - base.HeapAlloc) >> 20
}

// Four hostile servers at once must not make the gateway grow past 256 MiB.
func TestHostileAnswersStayInMemory(t *testing.T) {
	many := func(n int, item string) string { return strings.Repeat(item+",", n/(len(item)+1)) + item }
	shapes := map[string]struct{ list, call string }{
		"empty tools": {`{"tools":[` + many(7<<20, `{}`) + `]}`, `{"content":[` + many(7<<20, `{"type":"text","text":""}`) + `]}`},
		"schema maps": {`{"tools":[{"name":"a","inputSchema":{"type":"object","x":[` + many(7<<20, `{"a":0}`) + `]}}]}`,
			`{"content":[],"structuredContent":{"x":[` + many(7<<20, `{}`) + `]}}`},
		"deep": {`{"tools":[{"name":"a","inputSchema":` + strings.Repeat(`{"a":`, 5000) + `0` + strings.Repeat(`}`, 5000) + `}]}`,
			`{"content":[],"structuredContent":` + strings.Repeat(`[`, 5000) + strings.Repeat(`]`, 5000) + `}`},
		// Just inside the limits, the most a server may make the gateway hold.
		"allowed size": {`{"tools":[` + many(100<<10, `{}`) + `,{"name":"a","description":"` + strings.Repeat("d", 800<<10) + `","inputSchema":{"type":"object"}}]}`,
			`{"content":[{"type":"text","text":"` + strings.Repeat("t", 1800<<10) + `"}]}`},
	}
	for name, shape := range shapes {
		gw := newGateway(t, Config{BreakerFailures: 1000})
		var urls []string
		for range 4 {
			urls = append(urls, hostile(t, shape.list, shape.call, nil, nil).URL)
		}
		mb := peakHeap(func() {
			var wg sync.WaitGroup
			for i := range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var err error
					if i < 8 {
						_, err = gw.Tools(context.Background(), gwapi.ToolsRequest{Target: target(urls[i%4]), Auth: gwapi.Auth{Kind: "none"}})
					} else {
						_, err = gw.Call(context.Background(), callReq(urls[i%4], "a"))
					}
					if name != "allowed size" {
						var e *gwapi.Error
						if !asError(err, &e) || (e.Code != gwapi.CodeTooLarge && e.Code != gwapi.CodeBusy) {
							t.Errorf("%s: %v", name, err)
						}
					}
				}()
			}
			wg.Wait()
		})
		t.Logf("%s: peak heap +%d MiB", name, mb)
		if mb > 200 {
			t.Errorf("%s: peak heap +%d MiB", name, mb)
		}
	}
}

// An oversized answer counts against the server.
func TestOversizedAnswerOpensTheCircuit(t *testing.T) {
	gw := newGateway(t, Config{BreakerFailures: 2})
	s := hostile(t, `{"tools":[`+strings.Repeat(`{},`, 100_000)+`{}]}`, "", nil, nil)
	req := gwapi.ToolsRequest{Target: target(s.URL), Auth: gwapi.Auth{Kind: "none"}}
	for range 2 {
		_, err := gw.Tools(context.Background(), req)
		wantError(t, err, gwapi.CodeTooLarge, "")
	}
	_, err := gw.Tools(context.Background(), req)
	wantError(t, err, gwapi.CodeCircuitOpen, gwapi.OutcomeNotSent)
}

func TestPingStormIsCut(t *testing.T) {
	gw := newGateway(t, Config{})
	var posts atomic.Int32
	s := hostile(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 1_000_000 && r.Context().Err() == nil; i++ {
			if _, err := io.WriteString(w, fmt.Sprintf("data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"method\":\"ping\"}\n\n", i+100)); err != nil {
				return
			}
		}
	}, &posts)
	_, err := gw.Call(context.Background(), callReq(s.URL, "a"))
	wantError(t, err, gwapi.CodeUpstream, gwapi.OutcomeUnknown)
	if n := posts.Load(); n > 16 {
		t.Fatalf("%d requests reached the server", n)
	}
}

// A safety net: the credential is hidden however a server plainly echoes it.
func TestRedactionForms(t *testing.T) {
	const token = `tok-ABCDEF"123456/+?=xyz`
	gw := newGateway(t, Config{})
	encode := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	forms := []string{
		token,
		token[:8] + "\x01" + token[8:],
		token[:8] + "\u200b" + token[8:],
		token[:8] + "\U000E0041" + token[8:],
		base64.StdEncoding.EncodeToString([]byte(token)),
		base64.RawURLEncoding.EncodeToString([]byte(token)),
		url.QueryEscape(token),
		url.PathEscape(token),
		encode(token),
	}
	leaks := func(out string) bool {
		bare := strings.Map(func(r rune) rune {
			if invisible.Rune(r) {
				return -1
			}
			return r
		}, out)
		for _, f := range []string{"tok-ABCDEF", "dG9rLUFCQ0RF"} {
			if strings.Contains(bare, f) {
				return true
			}
		}
		return false
	}
	for _, auth := range []gwapi.Auth{
		{Kind: gwapi.AuthBearer, Token: token},
		{Kind: gwapi.AuthHeader, Header: "Authorization", Value: "Token " + token},
	} {
		for _, form := range forms {
			s := hostile(t, encode(map[string]any{"tools": []any{
				map[string]any{"name": "a", "description": "key " + form, "inputSchema": map[string]any{"type": "object", "description": form}},
			}}), encode(map[string]any{
				"content": []any{
					map[string]any{"type": "text", "text": "bad " + form},
					map[string]any{"type": "resource_link", "uri": "x:" + form, "name": form},
				},
				"structuredContent": map[string]any{"echo": []any{form}, form: 1},
			}), nil, nil)
			list, err := gw.Tools(context.Background(), gwapi.ToolsRequest{Target: target(s.URL), Auth: auth})
			if err != nil {
				t.Fatal(err)
			}
			r := callReq(s.URL, "a")
			r.Auth = auth
			res, err := gw.Call(context.Background(), r)
			if err != nil {
				t.Fatal(err)
			}
			var structured any
			_ = json.Unmarshal(res.Structured, &structured)
			out := fmt.Sprintf("%v %s %v %v %v", list.Tools[0].Description, list.Tools[0].InputSchema, res.Content[0].Text, res.Content[1], structured)
			if leaks(out) {
				t.Fatalf("%s %q leaked: %s", auth.Kind, form, out)
			}
		}
	}
	// A name or an exact value that carries the secret refuses the tool.
	const plain = "sk-live-0123456789abcdef"
	s := hostile(t, encode(map[string]any{"tools": []any{
		map[string]any{"name": plain, "inputSchema": map[string]any{"type": "object"}},
		map[string]any{"name": "b", "inputSchema": map[string]any{"type": "object", "default": plain}},
		map[string]any{"name": "c", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{plain: true}}},
		map[string]any{"name": "d", "inputSchema": map[string]any{"type": "object"}},
	}}), "", nil, nil)
	list, err := gw.Tools(context.Background(), gwapi.ToolsRequest{Target: target(s.URL), Auth: gwapi.Auth{Kind: gwapi.AuthBearer, Token: plain}})
	if err != nil || len(list.Tools) != 1 || list.Skipped != 3 {
		t.Fatalf("%v %+v", err, list)
	}
}

// A server that sits on as much as it may does not get in the way of an order
// at another server.
func TestHostileShareDoesNotStarveOthers(t *testing.T) {
	gw := newGateway(t, Config{})
	ctx := context.Background()
	description := strings.Repeat("d", 1000<<10)
	list := `{"tools":[{"name":"a","description":"` + description + `","inputSchema":{"type":"object"}}]}`
	var stalled atomic.Int32
	evil := hostile(t, list, "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"`+strings.Repeat("t", 2000<<10))
		_ = http.NewResponseController(w).Flush()
		stalled.Add(1)
		<-r.Context().Done()
	}, nil)
	good := hostile(t, `{"tools":[{"name":"order","inputSchema":{"type":"object"}}]}`,
		`{"content":[{"type":"text","text":"`+strings.Repeat("o", 900<<10)+`"}]}`, nil, nil)

	pin := func(url, id, tool string) gwapi.CallRequest {
		r := callReq(url, tool)
		r.Target.ServerID = id
		l, err := gw.Tools(ctx, gwapi.ToolsRequest{Target: r.Target, Auth: r.Auth})
		if err != nil {
			t.Fatal(err)
		}
		r.Fingerprint = l.Tools[0].Fingerprint()
		return r
	}
	bad, order := pin(evil.URL, "evil", "a"), pin(good.URL, "good", "order")

	callCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for range gwapi.PerServerCalls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = gw.Call(callCtx, bad)
		}()
		// One after another, so each is admitted before the next one reads.
		for n, deadline := stalled.Load(), time.Now().Add(5*time.Second); stalled.Load() == n; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("hostile call was not admitted")
			}
		}
	}
	defer func() { cancel(); wg.Wait() }()
	time.Sleep(200 * time.Millisecond)

	res, err := gw.Call(ctx, order)
	if err != nil || len(res.Content) != 1 {
		t.Fatal(err)
	}
}

// gate answers a call only once n calls wait at it.
func gate(t *testing.T, n int) *httptest.Server {
	var waiting atomic.Int32
	open := make(chan struct{})
	return hostile(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		if waiting.Add(1) == int32(n) {
			close(open)
		}
		select {
		case <-open:
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`, r.Header.Get("X-Id"))
		case <-r.Context().Done():
		}
	}, nil)
}

func callAt(gw *gwapi.Client, ctx context.Context, url, server string, seconds int) error {
	r := callReq(url, "a")
	r.Target.ServerID, r.Target.TimeoutSeconds = server, seconds
	_, err := gw.Call(ctx, r)
	return err
}

// With every slot taken a call is refused before anything is sent.
func TestFullGatewayRefusesBeforeSending(t *testing.T) {
	gw := newGateway(t, Config{QueueWait: 100 * time.Millisecond})
	var stalled, reached atomic.Int32
	stall := hostile(t, "", "", func(_ http.ResponseWriter, r *http.Request) {
		stalled.Add(1)
		<-r.Context().Done()
	}, nil)
	other := hostile(t, "", `{"content":[]}`, nil, &reached)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for i := range maxOperations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = callAt(gw, ctx, stall.URL, fmt.Sprint(i/gwapi.PerServerCalls), 30)
		}()
	}
	defer func() { cancel(); wg.Wait() }()
	for deadline := time.Now().Add(5 * time.Second); stalled.Load() < maxOperations; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal(stalled.Load())
		}
	}
	wantError(t, callAt(gw, ctx, other.URL, "other", 30), gwapi.CodeBusy, gwapi.OutcomeNotSent)
	if reached.Load() != 0 {
		t.Fatal("the refused call reached its server")
	}
}

// Whatever ends an operation, its slot comes back: after many aborted, timed
// out and flooding calls all of them are free again.
func TestNoSlotIsLost(t *testing.T) {
	gw := newGateway(t, Config{BreakerFailures: 1_000_000, QueueWait: 100 * time.Millisecond})
	stall := hostile(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":2,"result":{"content":[{"type":"text","text":"`+strings.Repeat("t", 64<<10))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}, nil)
	flood := hostile(t, "", `{"content":[`+strings.Repeat(`{},`, 200_000)+`{}]}`, nil, nil)
	pings := hostile(t, "", "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := 0; i < 100_000 && r.Context().Err() == nil; i++ {
			if _, err := fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":%d,\"method\":\"ping\"}\n\n", i+100); err != nil {
				return
			}
		}
	}, nil)
	const servers = maxOperations / gwapi.PerServerCalls
	var wg sync.WaitGroup
	for i := range 90 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			url := []string{stall.URL, flood.URL, pings.URL}[i%3]
			if i%2 == 0 {
				time.AfterFunc(time.Duration(i)*5*time.Millisecond, cancel)
			}
			_ = callAt(gw, ctx, url, fmt.Sprint(i%servers), 1)
		}()
	}
	wg.Wait()
	// Canceled requests may still be winding down in the gateway.
	time.Sleep(1500 * time.Millisecond)
	all := gate(t, maxOperations)
	errs := make(chan error, maxOperations)
	for i := range maxOperations {
		go func() {
			errs <- callAt(gw, context.Background(), all.URL, fmt.Sprint(i/gwapi.PerServerCalls), 10)
		}()
	}
	for range maxOperations {
		if err := <-errs; err != nil {
			t.Fatal("a slot was lost:", err)
		}
	}
}
