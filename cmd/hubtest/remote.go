package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// internalPaths must not exist on the public listener.
var internalPaths = []string{"/", "/login", "/healthz", "/readyz", "/metrics", "/memories", "/admin", "/tasks",
	"/v1/me", "/v1/memories", "/v1/export", "/v1/work/claim", "/v1/home/entities", "/invite/x", "/approve/x", "/.env"}

// checkPublic runs the checks shared by the simulated (A17 local) and the live
// test of the public listener.
func checkPublic(ctx context.Context, r *reporter, base string, rt http.RoundTripper, status string) {
	hc := &http.Client{Transport: rt, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, path string) (*http.Response, string, error) {
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader("{}"))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := hc.Do(req)
		if err != nil {
			return nil, "", fmt.Errorf("%s: connection failed", path)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp, string(body), nil
	}
	r.check("A17", status+"tools cannot be used without signing in (401 with an OAuth challenge)", func() (string, error) {
		resp, body, err := request("POST", "/mcp")
		if err != nil {
			return "", err
		}
		challenge := resp.Header.Get("WWW-Authenticate")
		if resp.StatusCode != 401 || !strings.Contains(challenge, `resource_metadata="`+base+`/.well-known/oauth-protected-resource/mcp"`) {
			return "", fmt.Errorf("status %d, wrong WWW-Authenticate challenge", resp.StatusCode)
		}
		if strings.Contains(body, "memory_search") {
			return "", errors.New("an answer without sign-in returned the list of tools")
		}
		return "", nil
	})
	r.check("A17", status+"OAuth metadata point to the public address and require PKCE S256", func() (string, error) {
		for path, needles := range map[string][]string{
			"/.well-known/oauth-protected-resource/mcp": {`"` + base + `/mcp"`, base},
			"/.well-known/oauth-authorization-server":   {base, "S256", "registration_endpoint"},
		} {
			resp, body, err := request("GET", path)
			if err != nil {
				return "", err
			}
			if resp.StatusCode != 200 || !contains(body, needles[0]) {
				return "", fmt.Errorf("%s: status %d", path, resp.StatusCode)
			}
			for _, n := range needles {
				if !strings.Contains(body, n) {
					return "", fmt.Errorf("%s: an expected value is missing", path)
				}
			}
		}
		return "", nil
	})
	r.check("A17", status+"internal paths do not exist on the public interface", func() (string, error) {
		var open []string
		for _, p := range internalPaths {
			resp, _, err := request("GET", p)
			if err != nil {
				return "", err
			}
			if resp.StatusCode != 404 {
				open = append(open, fmt.Sprintf("%s=%d", p, resp.StatusCode))
			}
		}
		if len(open) > 0 {
			return "", errors.New("reachable paths: " + strings.Join(open, " "))
		}
		return fmt.Sprintf("%d paths return 404", len(internalPaths)), nil
	})
}

// realCall logs in with OAuth (or uses the token) and calls a real MCP tool.
func realCall(ctx context.Context, base string, rt http.RoundTripper, a Account) (string, error) {
	token := a.PAT
	if token == "" {
		set, err := oauthLogin(ctx, base, rt, a, "hubtest-"+randomURL(6))
		if err != nil {
			return "", err
		}
		token = set.Access
	}
	s, err := mcpConnect(ctx, base, token, rt)
	if err != nil {
		return "", errors.New("MCP did not connect")
	}
	defer s.Close()
	m, err := whoami(ctx, s)
	if err != nil {
		return "", err
	}
	if _, isErr, err := toolCall(ctx, s, "memory_search", map[string]any{"limit": 1}); err != nil || isErr {
		return "", errors.New("memory_search failed")
	}
	if a.Name != "" && m.Name != a.Name {
		return "", errors.New("a different identity from the one that signed in")
	}
	return "whoami and memory_search passed", nil
}

// cmdPublic is the local, simulated part of A17. It runs inside the network the
// tunnel would use, so it sees exactly what cloudflared would see.
func cmdPublic(r *reporter, args []string) error {
	var target, public *string
	env, err := commonFlags("public", args, func(f *flag.FlagSet) {
		target = f.String("target", "http://hub:8081", "address of the public listener in the tunnel network")
		public = f.String("public", "", "public address the server advertises")
	})
	if err != nil {
		return err
	}
	from, err := url.Parse(*public)
	if err != nil {
		return err
	}
	to, err := url.Parse(*target)
	if err != nil {
		return err
	}
	rt := rewrite{from: from, to: to, next: httpClient.Transport}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	checkPublic(ctx, r, *public, rt, "[simulated] ")
	r.check("A17", "[simulated] OAuth sign-in and a real MCP call over the public listener", func() (string, error) {
		a := env.Accounts["adam"]
		a.PAT = ""
		return realCall(ctx, *public, rt, a)
	})
	r.check("A17", "[simulated] 10 wrong passwords over the public listener lock public sign-in", func() (string, error) {
		return publicLockout(ctx, *public, rt, env.Accounts["eva"])
	})
	r.check("A17", "[simulated] internal interfaces are not reachable from the tunnel network", func() (string, error) {
		var reachable []string
		for _, addr := range []string{"api:8080", "postgres:5432", "ha-sim:8123", "ha-adapter:8090", "work-api:8082",
			"worker:9100", "host.docker.internal:8080"} {
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err == nil {
				conn.Close()
				reachable = append(reachable, addr)
			}
		}
		// The listener itself must answer, otherwise the probe proves nothing.
		conn, err := net.DialTimeout("tcp", to.Host, 2*time.Second)
		if err != nil {
			return "", errors.New("the public listener does not answer in the tunnel network")
		}
		conn.Close()
		if len(reachable) > 0 {
			return "", errors.New("reachable: " + strings.Join(reachable, " "))
		}
		return "", nil
	})
	return nil
}

// localOps does authenticated work on the local address: it is what has to keep
// working while the tunnel is down. What it creates it removes again.
func localOps(ctx context.Context, r *reporter, base string, a Account, home bool, homeAlias string) {
	var (
		s     *mcp.ClientSession
		token = a.PAT
	)
	connected := r.check("A17", "local sign-in with the tunnel stopped", func() (string, error) {
		how := "with a personal token"
		if token == "" {
			if a.Name == "" || a.Password == "" {
				return "", skipf("neither sign-in details nor a personal token given")
			}
			set, err := oauthLogin(ctx, base, nil, a, "hubtest-"+randomURL(6))
			if err != nil {
				return "", err
			}
			token, how = set.Access, "over OAuth"
		}
		var err error
		if s, err = mcpConnect(ctx, base, token, nil); err != nil {
			return "", errors.New("MCP did not connect")
		}
		_, err = whoami(ctx, s)
		return how, err
	})
	if !connected || s == nil {
		return
	}
	defer s.Close()
	call := func(tool string, args map[string]any) (string, error) {
		raw, isErr, err := toolCall(ctx, s, tool, args)
		if err == nil && isErr {
			err = fmt.Errorf("%s returned an error", tool)
		}
		return raw, err
	}
	r.check("A17", "local write and lookup in the memory with the tunnel stopped", func() (string, error) {
		mark := "mistni" + strings.Map(letters, strings.ToLower(randomURL(8)))
		var m memoryItem
		if _, err := toolOK(ctx, s, "memory_save", map[string]any{"space": "private", "text": "Zkouška " + mark}, &m); err != nil {
			return "", err
		}
		raw, err := call("memory_search", map[string]any{"query": mark})
		if err != nil || m.ID == "" || !strings.Contains(raw, m.ID) {
			return "", errors.New("the saved note cannot be found")
		}
		// Only a browser session may delete a record.
		if a.Name != "" && a.Password != "" {
			web, err := webSession(ctx, base, a)
			if err == nil {
				var p *page
				var f form
				if p, f, err = web.openForm(ctx, "/memories/"+m.ID+"/delete", "/delete", nil); err == nil {
					_, err = web.submit(ctx, p, f, first(f.Buttons))
				}
			}
			if err == nil {
				return "test note deleted", nil
			}
		}
		return "delete the test note " + m.ID + " in the web administration", nil
	})
	r.check("A17", "local creation and lookup of a task with the tunnel stopped", func() (string, error) {
		var t task
		if _, err := toolOK(ctx, s, "task_create", map[string]any{"type": "text.summarize", "space": "private",
			"instruction": "Zkouška místního přístupu", "idempotency_key": "live-" + randomURL(9)}, &t); err != nil {
			return "", err
		}
		if t.ID == "" {
			return "", errors.New("the task returned no ID")
		}
		raw, err := call("task_get", map[string]any{"id": t.ID})
		if err != nil || !strings.Contains(raw, t.ID) {
			return "", errors.New("the created task cannot be found")
		}
		// Do not leave work for a real model behind.
		if resp, err := (&api{base: base, token: token}).do(ctx, "POST", "/v1/tasks/"+t.ID+"/cancel", nil); err != nil || resp.Status != 200 {
			return "task " + t.ID + " could not be cancelled", nil
		}
		return "task created and cancelled at once", nil
	})
	if !home {
		return
	}
	r.check("A17", "local read of Home Assistant with the tunnel stopped", func() (string, error) {
		alias := homeAlias
		if alias == "" {
			var list struct {
				Items []struct {
					Alias string `json:"alias"`
				} `json:"items"`
			}
			if _, err := toolOK(ctx, s, "home_read", nil, &list); err != nil {
				return "", err
			}
			if len(list.Items) == 0 {
				return "", errors.New("no value is allowed")
			}
			alias = list.Items[0].Alias
		}
		// A list of aliases exists even with Home Assistant down: only a value
		// read now proves the local access to it.
		var reading homeReading
		if _, err := toolOK(ctx, s, "home_read", map[string]any{"alias": alias}, &reading); err != nil {
			return "", err
		}
		now := time.Now()
		if err := reading.check(now); err != nil {
			return "", fmt.Errorf("%s: %w", alias, err)
		}
		return fmt.Sprintf("%s: source Home Assistant, measured %s, age %s", alias,
			reading.MeasuredAt.UTC().Format(time.RFC3339), now.Sub(reading.MeasuredAt).Round(time.Second)), nil
	})
}

// homeReading is what home_read says about one alias.
type homeReading struct {
	Alias      string    `json:"alias"`
	Value      string    `json:"value"`
	MeasuredAt time.Time `json:"measured_at"`
	FetchedAt  time.Time `json:"fetched_at"`
	Stale      bool      `json:"stale"`
	Demo       bool      `json:"demo"`
}

// check requires a current value from the real Home Assistant.
func (h homeReading) check(now time.Time) error {
	switch {
	case h.Demo:
		return errors.New("the source is made-up data, not Home Assistant")
	case h.Value == "" || h.Value == "unavailable" || h.Value == "unknown":
		return errors.New("the value is not available")
	case h.MeasuredAt.IsZero() || h.MeasuredAt.After(now.Add(time.Minute)):
		return errors.New("a valid measurement time is missing")
	case h.Stale:
		return fmt.Errorf("the value is old (measured %s)", h.MeasuredAt.UTC().Format(time.RFC3339))
	case h.FetchedAt.Before(now.Add(-2 * time.Minute)):
		return errors.New("the value was not read now, it was stored earlier")
	}
	return nil
}

// cmdLive is the automated part of the live A17 test (scripts/live.sh).
// The token or password comes from the environment, never from the arguments.
// The public address is only ever called with OAuth: a personal token is not
// accepted there.
func cmdLive(r *reporter, args []string) error {
	fl := flag.NewFlagSet("live", flag.ContinueOnError)
	base := fl.String("url", "", "public HTTPS address, for step local the local address")
	step := fl.String("step", "all", "all, down, local or recovered")
	home := fl.Bool("ha", false, "Home Assistant is connected (step local also checks home_read)")
	alias := fl.String("ha-alias", "", "alias of the value to read, empty = the first allowed one")
	account := fl.String("account", "", "sign-in name for OAuth")
	if err := fl.Parse(args); err != nil {
		return err
	}
	u, err := url.Parse(*base)
	if err != nil || u.Host == "" || (*step != "local" && u.Scheme != "https") {
		return errors.New("-url must be a public https:// address")
	}
	*base = strings.TrimRight(*base, "/")
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	a := Account{Name: *account, Password: secretValue(os.Getenv("HUBTEST_PASSWORD"))}
	call := func() (string, error) {
		if a.Name == "" || a.Password == "" {
			return "", skipf("no sign-in details for OAuth given")
		}
		return realCall(ctx, *base, nil, a)
	}
	switch *step {
	case "local":
		a.PAT = secretValue(os.Getenv("HUBTEST_TOKEN"))
		localOps(ctx, r, *base, a, *home, *alias)
	case "all":
		r.check("A17", "the public address answers over HTTPS with a valid certificate", func() (string, error) {
			resp, err := (&api{base: *base}).do(ctx, "GET", "/.well-known/oauth-protected-resource/mcp", nil)
			if err != nil {
				return "", errors.New("HTTPS connection failed (address, tunnel or certificate)")
			}
			if resp.Status != 200 {
				return "", fmt.Errorf("status %d", resp.Status)
			}
			return "", nil
		})
		checkPublic(ctx, r, *base, httpClient.Transport, "")
		r.check("A17", "a real MCP call over the public address", call)
	case "down":
		r.check("A17", "after the tunnel stops remote access is unavailable", func() (string, error) {
			time.Sleep(5 * time.Second)
			resp, err := (&api{base: *base}).do(ctx, "GET", "/.well-known/oauth-protected-resource/mcp", nil)
			// 502-504 and 530 are what the edge says when no tunnel is connected.
			if err == nil && !slices.Contains([]int{502, 503, 504, 530}, resp.Status) {
				return "", fmt.Errorf("the public address still answers with status %d", resp.Status)
			}
			return "", nil
		})
	case "recovered":
		r.check("A17", "after the tunnel is restored remote access works again", func() (string, error) {
			deadline := time.Now().Add(90 * time.Second)
			for {
				resp, err := (&api{base: *base}).do(ctx, "GET", "/.well-known/oauth-protected-resource/mcp", nil)
				if err == nil && resp.Status == 200 {
					return call()
				}
				if time.Now().After(deadline) {
					return "", errors.New("remote access did not come back within 90 s")
				}
				time.Sleep(3 * time.Second)
			}
		})
	default:
		return fmt.Errorf("unknown step %q", *step)
	}
	return nil
}
