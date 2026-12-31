package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// startHub runs the real hubd over a fresh database and returns the adults of
// the demo household with their tokens and passwords.
func startHub(t *testing.T) *Env {
	t.Helper()
	base := os.Getenv("HUB_TEST_DATABASE_URL")
	if base == "" {
		if os.Getenv("HUB_TEST_REQUIRE_DB") != "" {
			t.Fatal("HUB_TEST_DATABASE_URL is required")
		}
		t.Skip("HUB_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "t_a03_" + strings.ToLower(strings.Map(letters, randomURL(6)))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		_, _ = admin.Exec(ctx, "DROP ROLE IF EXISTS "+name)
		admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	owner := u.String()
	// A role of its own: the shared application role belongs to other tests.
	u.User = url.User(name)

	bin := filepath.Join(t.TempDir(), "hubd")
	if out, err := exec.Command("go", "build", "-o", bin, "../hubd").CombinedOutput(); err != nil {
		t.Fatalf("go build: %s", out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	env := &Env{BaseURL: "http://" + addr, Accounts: map[string]Account{}}
	vars := append(os.Environ(), "HUB_OWNER_DATABASE_URL="+owner, "HUB_DATABASE_URL="+u.String(), "HUB_APP_DB_ROLE="+name,
		"HUB_APP_DB_PASSWORD=a03-test", "HUB_SECRET_KEY="+strings.Repeat("A", 43)+"=", "HUB_BASE_URL="+env.BaseURL,
		"HUB_LISTEN="+addr, "HUB_DEMO=true")
	hubd := func(args ...string) []byte {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Env = vars
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("hubd %v: %v %s", args, err, stderr.String())
		}
		return out
	}
	hubd("migrate")
	hubd("admin", "demo-seed")

	var log bytes.Buffer
	serve := exec.Command(bin, "serve")
	serve.Env, serve.Stdout, serve.Stderr = vars, &log, &log
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = serve.Process.Kill()
		_ = serve.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if resp, err := httpClient.Get(env.BaseURL + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("hubd is not ready")
		}
	}
	for _, role := range []string{"adam", "eva"} {
		var token, invite struct {
			Token string `json:"token"`
			URL   string `json:"url"`
		}
		if err := json.Unmarshal(hubd("admin", "token", "create", "--principal", role, "--name", "hubtest", "--json"), &token); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(hubd("admin", "invite", "--principal", role, "--json"), &invite); err != nil {
			t.Fatal(err)
		}
		a := Account{Name: role, PAT: token.Token, Password: "T-" + randomURL(18)}
		if err := acceptInvite(ctx, env.BaseURL, invite.URL, a.Password); err != nil {
			t.Fatal(err)
		}
		env.Accounts[role] = a
	}
	return env
}

// M1: one MCP client saves the family trip and the private gift, a second,
// independent one finds only the trip. Against the real server and database.
func TestA03ThroughMCP(t *testing.T) {
	env := startHub(t)
	var lines bytes.Buffer
	r := &reporter{out: &lines}
	// The scenario reports its own step names; what it really sent is counted
	// on the wire.
	traffic := recordTraffic(t)
	a03(t.Context(), r, env, "adam", "eva", "")
	a03(t.Context(), r, env, "eva", "adam", " (the other way round)")
	traffic.require(t, env, "adam", "eva")
	if r.failed != 0 {
		t.Fatalf("A03 failed:\n%s", lines.String())
	}
	for _, suffix := range []string{"", " (the other way round)"} {
		for _, name := range []string{"creating a private and a family note",
			"second MCP client after the first one ends: finds the trip, the gift nowhere, counts match"} {
			if !strings.Contains(lines.String(), `"name":"`+name+suffix+`","status":"pass"`) {
				t.Errorf("%q did not pass:\n%s", name+suffix, lines.String())
			}
		}
	}
}

// wire is one request of the scenario as the server receives it.
type wire struct {
	token, method, path string
	rpc, tool           string // of an MCP request
}

type trafficLog struct {
	next http.RoundTripper
	mu   sync.Mutex
	sent []wire
}

func (l *trafficLog) RoundTrip(r *http.Request) (*http.Response, error) {
	w := wire{token: strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), method: r.Method, path: r.URL.Path}
	if r.URL.Path == "/mcp" && r.Body != nil {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		r = r.Clone(r.Context())
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var call struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(raw, &call)
		w.rpc, w.tool = call.Method, call.Params.Name
	}
	l.mu.Lock()
	l.sent = append(l.sent, w)
	l.mu.Unlock()
	return l.next.RoundTrip(r)
}

func recordTraffic(t *testing.T) *trafficLog {
	t.Helper()
	old := httpClient.Transport
	l := &trafficLog{next: old}
	httpClient.Transport = l
	t.Cleanup(func() { httpClient.Transport = old })
	return l
}

// require checks M1 for both directions on what was sent: the author's client
// connects and calls memory_save twice over MCP, nothing is written over
// REST, then the other adult's own client connects and searches, and the
// author's sends nothing over MCP any more. The server keeps no MCP session, so
// closing the first client is not visible on the wire.
func (l *trafficLog) require(t *testing.T, env *Env, first, second string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.sent {
		if w.method == http.MethodPost && w.path == "/v1/memories" {
			t.Error("a note was written over REST")
		}
	}
	var got []string
	for _, w := range l.sent {
		step := ""
		switch {
		// How a client opens its connection, by protocol version.
		case w.rpc == "initialize" || w.rpc == "server/discover":
			step = "connect"
		case w.rpc == "tools/call" && (w.tool == "memory_save" || w.tool == "memory_search"):
			step = w.tool
		default:
			continue
		}
		who := "?"
		for _, name := range []string{first, second} {
			if w.token == env.Accounts[name].PAT {
				who = name
			}
		}
		// Repeated searches of one client say nothing new.
		if step = who + " " + step; step != who+" memory_search" || len(got) == 0 || got[len(got)-1] != step {
			got = append(got, step)
		}
	}
	var want []string
	for _, d := range [][2]string{{first, second}, {second, first}} {
		want = append(want, d[0]+" connect", d[0]+" memory_save", d[0]+" memory_save",
			d[1]+" connect", d[1]+" memory_search")
	}
	if !slices.Equal(got, want) {
		t.Errorf("MCP calls on the wire:\n got %q\nwant %q", got, want)
	}
}
