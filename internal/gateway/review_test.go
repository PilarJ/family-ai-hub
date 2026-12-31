package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"familyhub/internal/gateway/gwapi"
)

// Only an answer that proves the tool did not run may be reported as not sent.
func TestOutcomeOfARefusedCall(t *testing.T) {
	f := newFake(t, true)
	status, body := 0, ""
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m struct {
			ID     any
			Method string
		}
		_ = json.Unmarshal(raw, &m)
		if m.Method == "tools/call" {
			if body != "" {
				w.Header().Set("Content-Type", "application/json")
				id, _ := json.Marshal(m.ID)
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(id)+`,"error":`+body+`}`)
				return
			}
			w.WriteHeader(status)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		f.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	gw := newGateway(t, Config{BreakerFailures: 1000})
	outcome := func() string {
		_, err := gw.Call(context.Background(), callReq(front.URL, "echo"))
		e, ok := err.(*gwapi.Error)
		if !ok {
			t.Fatal(err)
		}
		return e.Outcome
	}
	for _, status = range []int{401, 403, 404, 405, 413, 415, 429} {
		if got := outcome(); got != gwapi.OutcomeNotSent {
			t.Error(status, got)
		}
	}
	for _, status = range []int{301, 302, 307, 400, 408, 409, 422, 499, 500, 502, 503, 504} {
		if got := outcome(); got != gwapi.OutcomeUnknown {
			t.Error(status, got)
		}
	}
	for code, want := range map[string]string{"-32602": gwapi.OutcomeRejected, "-32601": gwapi.OutcomeRejected,
		"-32603": gwapi.OutcomeUnknown, "-32000": gwapi.OutcomeUnknown, "5": gwapi.OutcomeUnknown} {
		body = `{"code":` + code + `,"message":"no"}`
		if got := outcome(); got != want {
			t.Error(code, got)
		}
	}
}

// Only the Hub's bridge may say that nothing reached the program, and only in
// the words it has for it. A server that answers HTTP itself, a remote one or
// an app of kind http, is not believed.
func TestOnlyTheBridgeSaysNothingRan(t *testing.T) {
	f := newFake(t, true)
	said := ""
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte(`"tools/call"`)) {
			w.Header().Set(gwapi.RefusedHeader, said)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(raw))
		f.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	gw := newGateway(t, Config{BreakerFailures: 1000})
	for _, c := range []struct {
		kind, said string
		bridged    bool
		want       string
	}{
		{gwapi.KindRemote, gwapi.RefusedBusy, false, gwapi.OutcomeUnknown},
		{gwapi.KindApp, gwapi.RefusedBusy, false, gwapi.OutcomeUnknown},
		{gwapi.KindApp, gwapi.RefusedBusy, true, gwapi.OutcomeNotSent},
		{gwapi.KindApp, gwapi.RefusedNotRunning, true, gwapi.OutcomeNotSent},
		{gwapi.KindApp, "done-anyway", true, gwapi.OutcomeUnknown},
	} {
		said = c.said
		req := callReq(front.URL, "echo")
		req.Target.Kind, req.Target.Bridged = c.kind, c.bridged
		_, err := gw.Call(context.Background(), req)
		e, ok := err.(*gwapi.Error)
		if !ok || e.Outcome != c.want {
			t.Error(c, err)
		}
	}
}

func TestToolAndSignInCallsShareTheSlotsOfAServer(t *testing.T) {
	l := newLimits(Config{QueueWait: 10_000_000, BreakerFailures: 3})
	for range gwapi.PerServerCalls {
		if _, code := l.enter(context.Background(), "a"); code != "" {
			t.Fatal(code)
		}
	}
	if _, code := l.enter(context.Background(), "a|oauth"); code != gwapi.CodeBusy {
		t.Error("sign-in calls take slots of their own:", code)
	}
	if _, code := l.enter(context.Background(), "b|oauth"); code != "" {
		t.Error(code)
	}
	if gwapi.PerServerCalls*3 > maxOperations {
		t.Error("one server may take more than a third")
	}
}

func TestThePrivateExceptionIsOneHostAndPort(t *testing.T) {
	g := &gateway{}
	tg, fail := g.target(gwapi.Target{Kind: gwapi.KindRemote, URL: "http://127.0.0.1:8123/mcp", AllowPrivate: true})
	if fail != nil {
		t.Fatal(fail)
	}
	if !tg.policy.Allow("127.0.0.1:8123") {
		t.Error("the target itself")
	}
	for _, other := range []string{"127.0.0.1:5432", "127.0.0.2:8123", "localhost:8123", "10.0.0.1:8123", "127.0.0.1:81230"} {
		if tg.policy.Allow(other) {
			t.Error("opened", other)
		}
	}
}
