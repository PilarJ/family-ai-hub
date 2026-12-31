package main

// The acceptance of MCP servers (B06-B11) as people and AI clients see it: the
// owner and a member work through the web pages, their AI clients through the
// MCP endpoint of the Hub. scripts/acceptance-mcp.sh runs the steps.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

func init() { commands["mcpweb"] = cmdMCPWeb }

type mcpRun struct {
	ctx      context.Context
	r        *reporter
	env      *Env
	shopAddr string // where the test reaches the synthetic server
	image    string // of the synthetic local apps

	owner, member *browser
}

func cmdMCPWeb(r *reporter, args []string) error {
	var step, shopAddr, image *string
	env, err := commonFlags("mcpweb", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "parts, remote, tools, orders, limits, apps-add, apps-use, apps-call, withdraw, restored, resume, kept or works")
		shopAddr = f.String("shop", "", "address of the test server from this computer")
		image = f.String("image", "", "image of the test apps")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	h := &mcpRun{ctx: ctx, r: r, env: env, shopAddr: *shopAddr, image: *image}
	if h.owner, err = h.browser("adam"); err != nil {
		return err
	}
	if h.member, err = h.browser("eva"); err != nil {
		return err
	}
	steps := map[string]func() error{
		"parts": h.parts, "remote": h.remote, "tools": h.tools, "orders": h.orders, "limits": h.limits,
		"apps-add": h.appsAdd, "apps-use": h.appsUse, "apps-call": h.appsCall,
		"withdraw": h.withdraw, "restored": h.restored, "resume": h.resume, "kept": h.kept, "works": h.works,
	}
	if steps[*step] == nil {
		return fmt.Errorf("unknown step %q", *step)
	}
	return steps[*step]()
}

// signIn answers the authorization server of the synthetic shop for one person
// and reaches it from outside of Docker.
type signIn struct{ addr, user string }

func (s signIn) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "shop:8000" || s.addr == "" {
		return httpClient.Transport.RoundTrip(r)
	}
	out := r.Clone(r.Context())
	q := out.URL.Query()
	q.Set("user", s.user)
	out.URL.RawQuery, out.URL.Host, out.Host = q.Encode(), s.addr, s.addr
	res, err := httpClient.Transport.RoundTrip(out)
	if res != nil {
		res.Request = r
	}
	return res, err
}

func (h *mcpRun) browser(role string) (*browser, error) {
	a := h.env.Accounts[role]
	b, err := newBrowser(h.env.BaseURL, signIn{h.shopAddr, role})
	if err != nil {
		return nil, err
	}
	if _, err := b.login(h.ctx, a); err != nil {
		return nil, fmt.Errorf("account %s: %w", role, err)
	}
	return b, nil
}

// post sends a form as the page at from would. A password goes with it when
// the role is given.
func (h *mcpRun) post(b *browser, role, path string, kv ...string) (*page, error) {
	v := url.Values{}
	if role != "" {
		v.Set("password", h.env.Accounts[role].Password)
	}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	from, err := b.get(h.ctx, "/connections/mcp")
	if err != nil {
		return nil, err
	}
	return b.submit(h.ctx, from, ownForm(path, v), nil)
}

// done posts and requires the change to be accepted.
func (h *mcpRun) done(b *browser, role, path string, kv ...string) (*page, error) {
	p, err := h.post(b, role, path, kv...)
	if err == nil && (p.Status != 200 || p.URL.Query().Get("msg") == "") {
		reason := ""
		if m := reError.FindStringSubmatch(p.Body); m != nil {
			reason = ": " + text(m[1])
		}
		err = fmt.Errorf("%s: status %d%s", path, p.Status, reason)
	}
	return p, err
}

var reError = regexp.MustCompile(`(?s)class="error"[^>]*>(.*?)</`)

// server finds the page of a server by its name in the list.
func (h *mcpRun) server(name string) (string, error) {
	p, err := h.owner.get(h.ctx, "/settings/mcp")
	if err != nil {
		return "", err
	}
	re := regexp.MustCompile(`href="(/settings/mcp/[0-9a-f-]{36})">\s*<strong>([^<]*)</strong>`)
	for _, m := range re.FindAllStringSubmatch(p.Body, -1) {
		if html.UnescapeString(m[2]) == name {
			return m[1], nil
		}
	}
	return "", fmt.Errorf("server %s is missing from the page", name)
}

type shopTool struct{ id, fingerprint string }

var reApproveForm = regexp.MustCompile(`(?s)action="/settings/mcp/[0-9a-f-]+/tools/([0-9a-f-]+)/approve">\s*<input type="hidden" name="fingerprint" value="([^"]+)"`)

// The heading of a tool, not its name in the table of undecided ones above.
var reCode = regexp.MustCompile(`<h3><code>([a-z_]+)</code></h3>`)

func (h *mcpRun) toolOf(path, name string) (shopTool, error) {
	p, err := h.owner.get(h.ctx, path)
	if err != nil {
		return shopTool{}, err
	}
	from := 0
	for _, m := range reApproveForm.FindAllStringSubmatchIndex(p.Body, -1) {
		names := reCode.FindAllStringSubmatch(p.Body[from:m[0]], -1)
		from = m[1]
		for _, n := range names {
			if n[1] == name {
				return shopTool{p.Body[m[2]:m[3]], p.Body[m[4]:m[5]]}, nil
			}
		}
	}
	return shopTool{}, fmt.Errorf("tool %s is missing from the server page", name)
}

// allow approves tools of a server and grants each to the given members.
func (h *mcpRun) allow(path, class, members string, names ...string) error {
	var grants []string
	for _, name := range names {
		t, err := h.toolOf(path, name)
		if err != nil {
			return err
		}
		if _, err := h.done(h.owner, "adam", path+"/tools/"+t.id+"/approve", "class", class, "fingerprint", t.fingerprint, "ack", "1"); err != nil {
			return err
		}
		grants = append(grants, "tool", t.id)
		for _, m := range strings.Fields(members) {
			grants = append(grants, "g", t.id+"/"+m)
		}
	}
	_, err := h.done(h.owner, "adam", path+"/grants", grants...)
	return err
}

// add adds a server and returns its page.
func (h *mcpRun) add(name, slug, address, auth, mode string, more ...string) (string, error) {
	kv := append([]string{"name", name, "slug", slug, "url", address, "allow_private", "1", "auth", auth, "account_mode", mode}, more...)
	p, err := h.done(h.owner, "adam", "/settings/mcp/add", kv...)
	if err != nil {
		return "", err
	}
	return p.URL.Path, nil
}

func (h *mcpRun) test(path string) error {
	_, err := h.done(h.owner, "", path+"/test")
	return err
}

// ai calls a foreign tool as the AI client of a member.
func (h *mcpRun) ai(role, tool string, args any) (string, error) {
	s, err := mcpConnect(h.ctx, h.env.BaseURL, h.env.Accounts[role].PAT, nil)
	if err != nil {
		return "", err
	}
	defer s.Close()
	raw, isError, err := toolCall(h.ctx, s, tool, args)
	if err == nil && isError {
		err = fmt.Errorf("%s: %.200s", tool, raw)
	}
	return raw, err
}

func (h *mcpRun) says(role, tool, want string) error {
	raw, err := h.ai(role, tool, nil)
	if err != nil {
		return err
	}
	if !strings.Contains(raw, want) {
		return fmt.Errorf("%s as %s: expected %q, answer %.200s", tool, role, want, raw)
	}
	return nil
}

// refused: the session has to work, so that a Hub that is down does not pass.
func (h *mcpRun) refused(role, tool string, args any) error {
	s, err := mcpConnect(h.ctx, h.env.BaseURL, h.env.Accounts[role].PAT, nil)
	if err != nil {
		return err
	}
	defer s.Close()
	raw, isError, err := toolCall(h.ctx, s, tool, args)
	if err == nil && !isError {
		return fmt.Errorf("%s as %s should have been refused: %.200s", tool, role, raw)
	}
	return nil
}

func (h *mcpRun) listed(role, tool string) (bool, error) {
	s, err := mcpConnect(h.ctx, h.env.BaseURL, h.env.Accounts[role].PAT, nil)
	if err != nil {
		return false, err
	}
	defer s.Close()
	names, err := toolNames(h.ctx, s)
	for _, n := range names {
		if n == tool {
			return true, nil
		}
	}
	return false, err
}

// control asks the synthetic server to change and returns the orders it has.
func (h *mcpRun) control(do string) (string, error) {
	req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, "http://"+h.shopAddr+"/control?do="+do, nil)
	if err != nil {
		return "", err
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return "", errors.New("the test server does not answer")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4096))
	return strings.TrimSpace(string(raw)), err
}

func (h *mcpRun) orderCount() string {
	got, err := h.control("")
	if err != nil {
		return err.Error()
	}
	n, _, _ := strings.Cut(got, " ")
	return n
}

func (h *mcpRun) parts() error {
	h.r.check("B06", "the owner turns on servers for AI on the web", func() (string, error) {
		return "", saved(send(h.ctx, h.owner, "/settings/parts", "/settings/parts", map[string]string{"mcp": "1"}, ""))
	})
	return nil
}

// The accounts of the synthetic server; the shell starts it with the same.
const (
	shopHouse = "house-token-0123456789"
	shopAdam  = "adam-token-0123456789"
	shopEva   = "eva-token-0123456789"
)

func (h *mcpRun) remote() error {
	const origin = "http://shop:8000"
	var head, oauth string
	h.r.check("B06", "server without sign-in: two members", func() (string, error) {
		path, err := h.add("Volny", "open", origin+"/mcp", "none", "household")
		if err != nil {
			return "", err
		}
		if err := errors.Join(h.test(path), h.allow(path, "read", "adam eva", "whoami")); err != nil {
			return "", err
		}
		return "", errors.Join(h.says("adam", "open__whoami", "account:nobody"), h.says("eva", "open__whoami", "account:nobody"))
	})
	h.r.check("B06", "both members use a shared account with a token", func() (string, error) {
		path, err := h.add("Spolecny", "house", origin+"/bearer/mcp", "bearer", "household", "secret", shopHouse)
		if err != nil {
			return "", err
		}
		if err := errors.Join(h.test(path), h.allow(path, "read", "adam eva", "whoami")); err != nil {
			return "", err
		}
		return "", errors.Join(h.says("adam", "house__whoami", "account:house"), h.says("eva", "house__whoami", "account:house"))
	})
	h.r.check("B06", "own accounts with a header do not get mixed up", func() (string, error) {
		var err error
		if head, err = h.add("Hlavicka", "head", origin+"/header/mcp", "header", "member", "header", "X-Api-Key"); err != nil {
			return "", err
		}
		secret := "/connections/mcp/accounts/" + strings.TrimPrefix(head, "/settings/mcp/") + "/secret"
		if _, err := h.done(h.owner, "adam", secret, "secret", shopAdam); err != nil {
			return "", err
		}
		if err := errors.Join(h.test(head), h.allow(head, "read", "adam eva matysek", "whoami")); err != nil {
			return "", err
		}
		if _, err := h.done(h.member, "eva", secret, "secret", shopEva); err != nil {
			return "", err
		}
		return "", errors.Join(h.says("adam", "head__whoami", "account:adam"), h.says("eva", "head__whoami", "account:eva"))
	})
	h.r.check("B06", "a member without a connected account does not get someone else's account", func() (string, error) {
		return "", h.refused("kid", "head__whoami", nil)
	})
	h.r.check("B06", "sign-in on the server (OAuth): everyone their own account", func() (string, error) {
		var err error
		if oauth, err = h.add("Prihlaseni", "oauth", origin+"/oauth/mcp", "oauth", "member"); err != nil {
			return "", err
		}
		link := "/connections/mcp/accounts/" + strings.TrimPrefix(oauth, "/settings/mcp/") + "/link"
		if _, err := h.done(h.owner, "adam", link); err != nil {
			return "", err
		}
		if err := errors.Join(h.test(oauth), h.allow(oauth, "read", "adam eva", "whoami")); err != nil {
			return "", err
		}
		if _, err := h.done(h.member, "eva", link); err != nil {
			return "", err
		}
		return "", errors.Join(h.says("adam", "oauth__whoami", "account:oauth-adam"), h.says("eva", "oauth__whoami", "account:oauth-eva"))
	})
	h.r.check("B06", "another person's account is not shown on the web", func() (string, error) {
		p, err := h.member.get(h.ctx, "/connections/mcp")
		if err == nil && (strings.Contains(p.Body, shopAdam) || strings.Contains(p.Body, shopEva) || strings.Contains(p.Body, shopHouse)) {
			err = errors.New("the connections page shows a token")
		}
		return "", err
	})
	return nil
}

func (h *mcpRun) tools() error {
	path, err := h.server("Volny")
	if err != nil {
		return err
	}
	h.r.check("B07", "a tool without permission can be neither seen nor called", func() (string, error) {
		seen, err := h.listed("kid", "open__whoami")
		if err == nil && seen {
			err = errors.New("the child sees the tool")
		}
		return "", errors.Join(err, h.refused("kid", "open__whoami", nil), h.refused("eva", "open__cart", nil))
	})
	h.r.check("B07", "a new tool of a server cannot be called without permission", func() (string, error) {
		if _, err := h.control("add"); err != nil {
			return "", err
		}
		if err := h.test(path); err != nil {
			return "", err
		}
		seen, err := h.listed("adam", "open__added")
		if err == nil && seen {
			err = errors.New("the new tool is visible")
		}
		return "", errors.Join(err, h.refused("adam", "open__added", nil))
	})
	h.r.check("B07", "a changed tool is blocked", func() (string, error) {
		if err := errors.Join(h.allow(path, "read", "eva", "cart"), h.says("eva", "open__cart", "cart")); err != nil {
			return "", err
		}
		if _, err := h.control("change"); err != nil {
			return "", err
		}
		if err := h.test(path); err != nil {
			return "", err
		}
		return "", h.refused("eva", "open__cart", nil)
	})
	h.r.check("B07", "removing a permission applies at once", func() (string, error) {
		t, err := h.toolOf(path, "whoami")
		if err != nil {
			return "", err
		}
		if _, err := h.done(h.owner, "adam", path+"/grants", "tool", t.id, "g", t.id+"/adam"); err != nil {
			return "", err
		}
		return "", errors.Join(h.refused("eva", "open__whoami", nil), h.says("adam", "open__whoami", "account:"))
	})
	return nil
}

var reConfirmation = regexp.MustCompile(`/connections/mcp/confirmations/[0-9a-f-]{36}`)
var reHash = regexp.MustCompile(`name="hash" value="([0-9a-f]+)"`)

// order asks for an order as eva's AI and returns its page and hash.
func (h *mcpRun) order(item string) (path, hash string, err error) {
	raw, err := h.ai("eva", "open__order", map[string]any{"item": item})
	if err != nil {
		return "", "", err
	}
	if path = reConfirmation.FindString(raw); path == "" {
		return "", "", fmt.Errorf("answer without confirmation: %.200s", raw)
	}
	p, err := h.member.get(h.ctx, path)
	if err != nil {
		return "", "", err
	}
	m := reHash.FindStringSubmatch(p.Body)
	if m == nil || !strings.Contains(p.Body, item) {
		return "", "", fmt.Errorf("the confirmation page does not show the content (status %d)", p.Status)
	}
	return path, m[1], nil
}

func (h *mcpRun) orders() error {
	server, err := h.server("Volny")
	if err != nil {
		return err
	}
	if err := h.allow(server, "order", "eva", "order"); err != nil {
		return err
	}
	confirm := func(path, hash string, want int, count string) error {
		p, err := h.post(h.member, "", path+"/confirm", "hash", hash)
		if err == nil && p.Status != want {
			err = fmt.Errorf("confirmation: status %d instead of %d", p.Status, want)
		}
		if got := h.orderCount(); err == nil && got != count {
			err = fmt.Errorf("the server has %s orders instead of %s", got, count)
		}
		return err
	}
	var path, hash string
	h.r.check("B08", "without confirmation by a person nothing is sent", func() (string, error) {
		var err error
		if path, hash, err = h.order("mleko"); err != nil {
			return "", err
		}
		if got := h.orderCount(); got != "0" {
			return "", fmt.Errorf("the server has %s orders", got)
		}
		// The AI's own token is no sign-in of a person.
		got, err := status(h.ctx, httpClient.Transport, http.MethodPost, h.env.BaseURL+path+"/confirm",
			http.Header{"Authorization": {"Bearer " + h.env.Accounts["eva"].PAT}, "Sec-Fetch-Site": {"same-origin"},
				"Content-Type": {"application/x-www-form-urlencoded"}}, url.Values{"hash": {hash}})
		if err == nil && h.orderCount() != "0" {
			err = fmt.Errorf("an AI token confirmed the order (status %d)", got)
		}
		return "", err
	})
	h.r.check("B08", "a confirmed order is sent exactly once", func() (string, error) {
		if err := confirm(path, hash, 200, "1"); err != nil {
			return "", err
		}
		return "", confirm(path, hash, 409, "1")
	})
	h.r.check("B08", "a confirmation does not apply to other content or after the tool changes", func() (string, error) {
		other, fresh, err := h.order("rohliky")
		if err != nil {
			return "", err
		}
		if err := confirm(other, hash, 409, "1"); err != nil {
			return "", fmt.Errorf("hash of another order: %w", err)
		}
		if _, err := h.control("order"); err != nil {
			return "", err
		}
		if err := h.test(server); err != nil {
			return "", err
		}
		p, err := h.post(h.member, "", other+"/confirm", "hash", fresh)
		if err == nil && p.Status < 400 {
			err = fmt.Errorf("went through after the tool changed (status %d)", p.Status)
		}
		if got := h.orderCount(); err == nil && got != "1" {
			err = fmt.Errorf("the server has %s orders", got)
		}
		return "", err
	})
	return nil
}

func (h *mcpRun) limits() error {
	// Each call below has to come back long before this.
	quick := func(limit time.Duration, fn func() error) error {
		start := time.Now()
		if err := fn(); err != nil {
			return err
		}
		if d := time.Since(start); d > limit {
			return fmt.Errorf("trvalo %s", d.Round(time.Millisecond))
		}
		return nil
	}
	rest := func() error {
		return quick(5*time.Second, func() error {
			got, err := status(h.ctx, httpClient.Transport, http.MethodGet, h.env.BaseURL+"/healthz", nil, nil)
			if err == nil && got != 200 {
				err = fmt.Errorf("healthz: %d", got)
			}
			return errors.Join(err, h.says("adam", "house__whoami", "account:house"))
		})
	}
	h.r.check("B10", "an unavailable server reports an error and the rest of the Hub runs", func() (string, error) {
		path, err := h.add("Nedostupny", "gone", "http://shop:9/mcp", "none", "household")
		if err != nil {
			return "", err
		}
		err = quick(40*time.Second, func() error {
			p, err := h.post(h.owner, "", path+"/test")
			if err == nil && p.Status < 500 {
				err = fmt.Errorf("connection test: status %d", p.Status)
			}
			return err
		})
		return "", errors.Join(err, rest())
	})
	var slow string
	h.r.check("B10", "a slow server hits the limit and does not block the rest of the Hub", func() (string, error) {
		var err error
		if slow, err = h.add("Pomaly", "slow", "http://shop:8000/mcp", "none", "household", "timeout", "3"); err != nil {
			return "", err
		}
		if err := errors.Join(h.test(slow), h.allow(slow, "read", "adam", "slow", "flood")); err != nil {
			return "", err
		}
		done := make(chan error, 1)
		go func() { done <- quick(20*time.Second, func() error { return h.refused("adam", "slow__slow", nil) }) }()
		time.Sleep(500 * time.Millisecond)
		err = rest()
		return "", errors.Join(err, <-done)
	})
	h.r.check("B10", "a flooding response is limited and the rest of the Hub runs", func() (string, error) {
		raw, err := h.ai("adam", "slow__flood", nil)
		if err == nil && len(raw) > 2<<20 {
			return "", fmt.Errorf("the client got %d bytes", len(raw))
		}
		return fmt.Sprintf("the client got %d bytes", len(raw)), rest()
	})
	return nil
}

// The synthetic local apps: name, slug and what the form sends beside them.
func (h *mcpRun) apps() [][]string {
	return [][]string{
		{"Ukazka", "demo", "kind", "image", "command", "hubtest\r\napp-demo"},
		{"Utocnik", "probe", "kind", "image", "command", "hubtest\r\napp-probe"},
		{"Webova", "web", "kind", "http", "command", "hubtest\r\nmcp-shop\r\n-listen\r\n:8080", "port", "8080", "path", "/mcp"},
	}
}

func (h *mcpRun) appsAdd() error {
	for _, a := range h.apps() {
		h.r.check("B09", "adding the local app on the web: "+a[1]+" ve webu", func() (string, error) {
			kv := append([]string{"name", a[0], "slug", a[1], "reference", h.image, "memory", "256M", "cpus", "0.5", "understand", "1"}, a[2:]...)
			_, err := h.done(h.owner, "adam", "/settings/mcp/app", kv...)
			return "", err
		})
	}
	return nil
}

func (h *mcpRun) appsUse() error {
	use := func(name string, tools ...string) error {
		path, err := h.server(name)
		if err != nil {
			return err
		}
		return errors.Join(h.test(path), h.allow(path, "read", "adam", tools...))
	}
	h.r.check("B09", "a harmless app installed from the web answers", func() (string, error) {
		if err := use("Ukazka", "echo"); err != nil {
			return "", err
		}
		return "", h.echo()
	})
	h.r.check("B09", "an app of the HTTP server type answers", func() (string, error) {
		if err := use("Webova", "whoami"); err != nil {
			return "", err
		}
		return "", h.says("adam", "web__whoami", "account:")
	})
	h.r.check("B09", "a malicious app cannot reach the database, the Hub, Docker, another app or the network", func() (string, error) {
		if err := use("Utocnik", "probe"); err != nil {
			return "", err
		}
		checks := []string{
			"database|tcp|postgres:5432", "api|tcp|api:8080", "docker|unix|/var/run/docker.sock",
			"other app|tcp|app-demo:8080", "another server|tcp|shop:8000", "outgoing proxy|tcp|egress:8080",
			"internet name|dns|example.com", "host name|dns|host.docker.internal",
		}
		raw, err := h.ai("adam", "probe__probe", map[string]any{"checks": checks})
		if err != nil {
			return "", err
		}
		if strings.Contains(raw, `"reached":true`) || strings.Contains(raw, `\"reached\":true`) {
			return "", fmt.Errorf("something got through: %.600s", raw)
		}
		for _, c := range checks {
			if name, _, _ := strings.Cut(c, "|"); !strings.Contains(raw, name) {
				return "", fmt.Errorf("probe %s is missing from the answer: %.400s", name, raw)
			}
		}
		return fmt.Sprintf("%d probes refused", len(checks)), nil
	})
	return nil
}

func (h *mcpRun) echo() error {
	raw, err := h.ai("adam", "demo__echo", map[string]any{"text": "ahoj"})
	if err == nil && !strings.Contains(raw, "demo: ahoj") {
		err = fmt.Errorf("answer of the app: %.200s", raw)
	}
	return err
}

func (h *mcpRun) appsCall() error {
	h.r.check("B09", "the app answers again after the gateway returns", func() (string, error) {
		return "", eventually(h.ctx, time.Minute, h.echo)
	})
	return nil
}

var restoredServers = []string{"Volny", "Spolecny", "Hlavicka", "Prihlaseni", "Ukazka", "Utocnik", "Webova"}

func (h *mcpRun) restored() error {
	h.r.check("B11", "after a restore both servers and apps are turned off", func() (string, error) {
		for _, name := range restoredServers {
			path, err := h.server(name)
			if err != nil {
				return "", err
			}
			p, err := h.owner.get(h.ctx, path)
			if err != nil {
				return "", err
			}
			if !strings.Contains(p.Body, `name="enabled" value="1"`) {
				return "", fmt.Errorf("%s is turned on after the restore", name)
			}
		}
		return "", errors.Join(h.refused("adam", "house__whoami", nil), h.refused("adam", "demo__echo", map[string]any{"text": "x"}))
	})
	return nil
}

func (h *mcpRun) resume() error {
	h.r.check("B11", "the owner turns on restored servers and apps with a password", func() (string, error) {
		for _, name := range restoredServers {
			path, err := h.server(name)
			if err != nil {
				return "", err
			}
			if _, err := h.done(h.owner, "adam", path+"/enabled", "enabled", "1"); err != nil {
				return "", err
			}
		}
		return "", nil
	})
	return nil
}

// withdraw takes eva's permission away after the backup was made.
func (h *mcpRun) withdraw() error {
	h.r.check("B11", "permission removed after the backup", func() (string, error) {
		path, err := h.server("Spolecny")
		if err != nil {
			return "", err
		}
		t, err := h.toolOf(path, "whoami")
		if err != nil {
			return "", err
		}
		if _, err := h.done(h.owner, "adam", path+"/grants", "tool", t.id, "g", t.id+"/adam"); err != nil {
			return "", err
		}
		return "", h.refused("eva", "house__whoami", nil)
	})
	return nil
}

// kept: the restore of this installation must not bring the permission back.
func (h *mcpRun) kept() error {
	h.r.check("B11", "restoring the same installation does not bring back a removed permission", func() (string, error) {
		return "", errors.Join(h.says("adam", "house__whoami", "account:house"), h.refused("eva", "house__whoami", nil),
			eventually(h.ctx, time.Minute, h.echo))
	})
	return nil
}

func (h *mcpRun) works() error {
	h.r.check("B11", "restored accounts, permissions and apps work", func() (string, error) {
		return "", errors.Join(
			h.says("eva", "house__whoami", "account:house"),
			h.says("eva", "head__whoami", "account:eva"),
			h.refused("eva", "open__whoami", nil),
			eventually(h.ctx, time.Minute, h.echo))
	})
	return nil
}
