package main

// B02 and B03: everything about Home Assistant and remote access is done
// through the web forms of a running installation, and nobody but the owner
// gets near them.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// The routes of the settings; a test compares them with internal/web.
var (
	settingsGET = []string{"/settings", "/settings/home", "/settings/home/entities", "/settings/remote",
		"/settings/update", "/settings/parts"}
	settingsPOST = []string{"/settings/home", "/settings/home/disconnect", "/settings/home/entities",
		"/settings/remote", "/settings/remote/token", "/settings/remote/disable",
		"/settings/update/window", "/settings/update/check", "/settings/update/install", "/settings/parts"}
)

const (
	simEntity    = "sensor.demo_battery_soc"
	simValue     = "76"
	simValue2    = "31" // the second simulator, HUB_SIM_BATTERY in acceptance.sh
	publicOrigin = "https://hub.example.test"
)

// recorder keeps everything the Hub answered, so that it can be searched for
// secrets afterwards. Bodies are copied as they are read: MCP streams them.
type recorder struct {
	next http.RoundTripper
	mu   sync.Mutex
	out  io.Writer
}

func (rc *recorder) Write(b []byte) (int, error) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.out.Write(b)
}

type teeBody struct {
	io.Reader
	io.Closer
}

func (rc *recorder) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := rc.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	path := r.URL.Path
	// What was sent is not what the Hub answered: an invitation in the address
	// would count as a leak.
	if strings.HasPrefix(path, "/invite/") {
		path = "/invite/…"
	}
	fmt.Fprintf(rc, "\n%s %s %d\n", r.Method, path, resp.StatusCode)
	_ = resp.Header.Write(rc)
	resp.Body = teeBody{io.TeeReader(resp.Body, rc), resp.Body}
	return resp, nil
}

// keepAnswers makes every client of this process keep the answers in path.
func keepAnswers(path string) error {
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	httpClient.Transport = &recorder{next: httpClient.Transport, out: f}
	return nil
}

// needle notes a secret that must not show up in answers, logs or audit.
func needle(path, value string) error {
	secretValue(value)
	if path == "" || value == "" {
		return nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(f, value)
	return errors.Join(err, f.Close())
}

// eventually repeats a check until it passes; settings are picked up within
// seconds, the tunnel takes longer.
func eventually(ctx context.Context, limit time.Duration, fn func() error) error {
	deadline := time.Now().Add(limit)
	for {
		err := fn()
		if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		time.Sleep(2 * time.Second)
	}
}

// send fills the form of a page that posts to action and presses its button, as
// a person would.
func send(ctx context.Context, b *browser, path, action string, set map[string]string, press string) (*page, error) {
	p, f, err := b.openForm(ctx, path, action, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range set {
		f.Values.Set(k, v)
	}
	btn := first(f.Buttons)
	if press != "" {
		if btn = pressed(f, "action", press); btn == nil {
			return nil, fmt.Errorf("button %[2]s is missing on page %[1]s", path, press)
		}
	}
	return b.submit(ctx, p, f, btn)
}

// saved requires the redirect with a confirmation message.
func saved(p *page, err error) error {
	switch {
	case err != nil:
		return err
	case p.Status != 200 || p.URL.Query().Get("msg") == "":
		return fmt.Errorf("%s: the change was not saved (status %d)", p.URL.Path, p.Status)
	}
	return nil
}

func rejected(p *page, err error) error {
	switch {
	case err != nil:
		return err
	case p.Status != 400 || p.URL.Query().Get("msg") != "":
		return fmt.Errorf("%s: expected a refusal, status %d", p.URL.Path, p.Status)
	}
	return nil
}

// pick ticks one entity in the picker under the given alias.
func pick(ctx context.Context, b *browser, entity, alias string) error {
	var p *page
	var f form
	// The list comes from the service that reads the home; it follows the
	// settings within seconds.
	err := eventually(ctx, 45*time.Second, func() (err error) {
		p, f, err = b.openForm(ctx, "/settings/home/entities?q="+url.QueryEscape(entity), "/settings/home/entities", nil)
		return err
	})
	if err != nil {
		return err
	}
	for _, n := range f.Values["row"] {
		if f.Values.Get("id_"+n) != entity {
			continue
		}
		f.Values.Set("include_"+n, "1")
		f.Values.Set("alias_"+n, alias)
		return saved(b.submit(ctx, p, f, first(f.Buttons)))
	}
	return fmt.Errorf("the selection does not offer %s", entity)
}

// reads asks the Hub over MCP, as an assistant would.
func reads(ctx context.Context, base, token, alias string) (homeReading, string, error) {
	var out homeReading
	s, err := mcpConnect(ctx, base, token, nil)
	if err != nil {
		return out, "", errors.New("MCP did not connect")
	}
	defer s.Close()
	raw, isErr, err := toolCall(ctx, s, "home_read", map[string]any{"alias": alias})
	if err != nil {
		return out, "", err
	}
	if isErr {
		return out, raw, errToolRefused
	}
	_, err = toolOK(ctx, s, "home_read", map[string]any{"alias": alias}, &out)
	return out, raw, err
}

var errToolRefused = errors.New("home_read returned an error")

// current waits for a value read now from the simulated Home Assistant.
func current(ctx context.Context, base, token, alias, want string) error {
	return eventually(ctx, 90*time.Second, func() error {
		v, _, err := reads(ctx, base, token, alias)
		switch {
		case err != nil:
			return err
		case v.Value != want || v.Stale || time.Since(v.FetchedAt) > time.Minute:
			return fmt.Errorf("%s: the value is not fresh from the simulator", alias)
		}
		return nil
	})
}

// gone waits until the Hub gives no value any more, for the named reason.
func gone(ctx context.Context, base, token, alias, reason string) error {
	return eventually(ctx, 60*time.Second, func() error {
		_, raw, err := reads(ctx, base, token, alias)
		switch {
		case err == nil:
			return fmt.Errorf("%s: the value is still returned", alias)
		case !errors.Is(err, errToolRefused):
			return err
		case !strings.Contains(raw, reason):
			return fmt.Errorf("%s: refused for another reason", alias)
		}
		return nil
	})
}

type webState struct {
	TunnelToken string `json:"tunnel_token"`
}

// cmdWebAdmin is the part of B02 done on the computer of the Hub.
func cmdWebAdmin(r *reporter, args []string) error {
	var step, state, answers, needles, haURL, haURL2, haTokenFile, haTokenFile2 *string
	env, err := commonFlags("webadmin", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "ha, remote-on, remote-token, remote-off or demo")
		state = f.String("state", "", "file passed between steps")
		answers = f.String("answers", "", "where to store the answers")
		needles = f.String("needles", "", "where to write the secret values")
		haURL = f.String("ha", "", "address of the fake Home Assistant")
		haURL2 = f.String("ha2", "", "address of the second, independent simulator")
		haTokenFile = f.String("ha-token-file", "", "token of the fake Home Assistant")
		haTokenFile2 = f.String("ha2-token-file", "", "token of the second simulator")
	})
	if err != nil {
		return err
	}
	if err := keepAnswers(*answers); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	owner := env.Accounts["owner"]
	if *step == "demo" {
		owner = env.Accounts["adam"]
	}
	b, err := webSession(ctx, env.BaseURL, owner)
	if err != nil {
		return err
	}
	switch *step {
	case "ha":
		var sims [2]simulator
		for i, s := range []struct{ url, file, value string }{{*haURL, *haTokenFile, simValue}, {*haURL2, *haTokenFile2, simValue2}} {
			raw, err := os.ReadFile(s.file)
			if err != nil {
				return err
			}
			sims[i] = simulator{s.url, strings.TrimSpace(string(raw)), s.value}
			if err := needle(*needles, sims[i].token); err != nil {
				return err
			}
		}
		if err := needle(*needles, owner.Password); err != nil {
			return err
		}
		b02HA(ctx, r, env, b, owner, sims[0], sims[1])
	case "remote-on", "remote-token":
		st := webState{TunnelToken: "eyJ" + randomURL(90)}
		if err := errors.Join(needle(*needles, st.TunnelToken), writeJSONFile(*state, st)); err != nil {
			return err
		}
		shows := func(state string) error {
			return eventually(ctx, 3*time.Minute, func() error {
				p, err := b.get(ctx, "/settings/remote")
				if err != nil {
					return err
				}
				if !strings.Contains(p.Body, state) {
					return fmt.Errorf("the page does not show the tunnel state %q", state)
				}
				return nil
			})
		}
		if *step == "remote-token" {
			r.check("B02", "changing the tunnel token on the web with password confirmation", func() (string, error) {
				if err := rejected(send(ctx, b, "/settings/remote", "/settings/remote/token",
					map[string]string{"token": st.TunnelToken, "password": "spatne-heslo-123"}, "")); err != nil {
					return "", err
				}
				if err := saved(send(ctx, b, "/settings/remote", "/settings/remote/token",
					map[string]string{"token": st.TunnelToken, "password": owner.Password}, "")); err != nil {
					return "", err
				}
				// A new token starts a new attempt; that it is the new one that
				// runs is shown by the trial program (acceptance.sh).
				return "", shows("připojuje se")
			})
			return nil
		}
		r.check("B02", "turning on remote access with a fake token: the tunnel state is failed", func() (string, error) {
			form := map[string]string{"public_url": publicOrigin, "token": st.TunnelToken, "sure": "1", "password": "spatne-heslo-123"}
			if err := rejected(send(ctx, b, "/settings/remote", "/settings/remote", form, "")); err != nil {
				return "", fmt.Errorf("without the correct password: %w", err)
			}
			form["password"] = owner.Password
			if err := saved(send(ctx, b, "/settings/remote", "/settings/remote", form, "")); err != nil {
				return "", err
			}
			return "", shows("nepodařilo se připojit")
		})
	case "remote-off":
		r.check("B02", "turning off remote access on the web", func() (string, error) {
			return "", saved(send(ctx, b, "/settings/remote", "/settings/remote/disable", nil, ""))
		})
	case "demo":
		r.check("B02", "demo refuses remote access", func() (string, error) {
			p, err := b.get(ctx, "/settings/remote")
			if err != nil {
				return "", err
			}
			if p.Status != 200 || !strings.Contains(p.Body, "Demo se do internetu nevystavuje") || strings.Contains(p.Body, `name="public_url"`) {
				return "", fmt.Errorf("the demo page offers to turn it on (status %d)", p.Status)
			}
			for _, path := range []string{"/settings/remote", "/settings/remote/token"} {
				form := url.Values{"public_url": {publicOrigin}, "token": {"eyJ" + randomURL(90)}, "sure": {"1"}, "password": {owner.Password}}
				res, err := b.submit(ctx, p, ownForm(path, form), nil)
				if err != nil {
					return "", err
				}
				if res.Status != 403 {
					return "", fmt.Errorf("%s: status %d instead of 403", path, res.Status)
				}
			}
			return "", nil
		})
	default:
		return fmt.Errorf("unknown step %q", *step)
	}
	return nil
}

// simulator is one fake Home Assistant and what only it answers.
type simulator struct{ url, token, value string }

// ownForm is a form a page did not offer, posted from the Hub's own origin.
func ownForm(action string, v url.Values) form {
	return form{Action: action, Method: http.MethodPost, Values: v}
}

func b02HA(ctx context.Context, r *reporter, env *Env, b *browser, owner Account, first, second simulator) {
	connect := func(ha simulator, password string) (*page, error) {
		return send(ctx, b, "/settings/home", "/settings/home", map[string]string{"url": ha.url, "token": ha.token, "password": password}, "save")
	}
	r.check("B02", "the Household part is turned on on the web", func() (string, error) {
		if err := saved(send(ctx, b, "/settings/parts", "/settings/parts", map[string]string{"home": "1"}, "")); err != nil {
			return "", err
		}
		p, err := b.get(ctx, "/settings/home")
		if err != nil || p.URL.Path != "/settings/home" {
			return "", errors.New("the Home Assistant page does not open")
		}
		return "", nil
	})
	r.check("B02", "Home Assistant: nothing is saved without the correct password", func() (string, error) {
		if err := rejected(connect(first, "spatne-heslo-123")); err != nil {
			return "", err
		}
		p, err := b.get(ctx, "/settings/home")
		if err != nil || strings.Contains(p.Body, first.url) {
			return "", errors.New("the address was saved anyway")
		}
		return "", nil
	})
	if !r.check("B02", "Home Assistant: connecting the fake one through the web form", func() (string, error) {
		p, err := send(ctx, b, "/settings/home", "/settings/home", map[string]string{"url": first.url, "token": first.token}, "test")
		if err != nil || p.Status != 200 || !strings.Contains(p.Body, "Spojení funguje") {
			return "", errors.New("the connection test did not pass")
		}
		return "", saved(connect(first, owner.Password))
	}) {
		return
	}
	r.check("B02", "selecting an entity on the web and reading the value over MCP", func() (string, error) {
		if err := pick(ctx, b, simEntity, "baterie"); err != nil {
			return "", err
		}
		return "", current(ctx, env.BaseURL, owner.PAT, "baterie", first.value)
	})
	r.check("B02", "changing an alias applies without a restart", func() (string, error) {
		if err := pick(ctx, b, simEntity, "akumulator"); err != nil {
			return "", err
		}
		if err := gone(ctx, env.BaseURL, owner.PAT, "baterie", "not_found"); err != nil {
			return "", err
		}
		return "", current(ctx, env.BaseURL, owner.PAT, "akumulator", first.value)
	})
	r.check("B02", "after changing the address and token the Hub reads the second simulator (another value)", func() (string, error) {
		if err := saved(connect(second, owner.Password)); err != nil {
			return "", err
		}
		p, err := b.get(ctx, "/settings/home")
		if err != nil || !strings.Contains(p.Body, second.url) {
			return "", errors.New("the new address is not on the page")
		}
		return "", current(ctx, env.BaseURL, owner.PAT, "akumulator", second.value)
	})
	r.check("B02", "after disconnecting on the web the Hub does not return the value", func() (string, error) {
		if err := saved(send(ctx, b, "/settings/home", "/settings/home/disconnect", map[string]string{"sure": "1"}, "")); err != nil {
			return "", err
		}
		return "", gone(ctx, env.BaseURL, owner.PAT, "akumulator", "není připojen")
	})
}

// status is the answer to one request that follows no redirect.
func status(ctx context.Context, rt http.RoundTripper, method, address string, header http.Header, v url.Values) (int, error) {
	hc := &http.Client{Transport: rt, Timeout: 20 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(v.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, address, body)
	if err != nil {
		return 0, err
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: connection failed", method, req.URL.Path)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body) // the recorder sees what is read
	return resp.StatusCode, nil
}

// everySettings tries all routes and returns those whose status is not wanted.
func everySettings(ctx context.Context, rt http.RoundTripper, base string, header func(method string) http.Header,
	v url.Values, want func(method string) int) ([]string, error) {
	var wrong []string
	for method, paths := range map[string][]string{http.MethodGet: settingsGET, http.MethodPost: settingsPOST} {
		for _, p := range paths {
			got, err := status(ctx, rt, method, base+p, header(method), v)
			if err != nil {
				return nil, err
			}
			if got != want(method) {
				wrong = append(wrong, fmt.Sprintf("%s %s=%d", method, p, got))
			}
		}
	}
	return wrong, nil
}

// enteredAttempt is attempt with one token for the whole run, noted so that it
// is searched for like every other secret the trial enters.
func enteredAttempt(needles, haURL string) (func(password string) url.Values, error) {
	token := attempt(haURL, "").Get("token")
	if err := needle(needles, token); err != nil {
		return nil, err
	}
	return func(password string) url.Values {
		v := attempt(haURL, password)
		v.Set("token", token)
		return v
	}, nil
}

// attempt is what somebody who wants to change the settings would send.
func attempt(haURL, password string) url.Values {
	return url.Values{"url": {haURL}, "token": {"cizi-" + randomURL(30)}, "action": {"save"}, "sure": {"1"},
		"public_url": {"https://cizi.example.test"}, "password": {password}, "mode": {"auto"}, "window_start": {"02:00"},
		"window_end": {"04:00"}, "home": {"1"}, "row": {"0"}, "id_0": {simEntity}, "include_0": {"1"}, "alias_0": {"cizi"}}
}

func sessionHeader(b *browser) http.Header {
	var parts []string
	for _, c := range b.hc.Jar.Cookies(b.base) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return http.Header{"Cookie": {strings.Join(parts, "; ")}, "Sec-Fetch-Site": {"same-origin"}}
}

// cmdWebAccess is the part of B03 on the private address.
func cmdWebAccess(r *reporter, args []string) error {
	var answers, needles, voiceInvite *string
	env, err := commonFlags("webaccess", args, func(f *flag.FlagSet) {
		answers = f.String("answers", "", "where to store the answers")
		needles = f.String("needles", "", "where to write the secret values")
		voiceInvite = f.String("voice-invite", "", "invitation of the voice account, the web must refuse it")
	})
	if err != nil {
		return err
	}
	if err := keepAnswers(*answers); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	rt := httpClient.Transport
	for _, role := range []string{"owner", "adult", "child"} {
		if err := needle(*needles, env.Accounts[role].Password); err != nil {
			return err
		}
	}
	const ha = "http://cizi.example.test:8123"
	attempted, err := enteredAttempt(*needles, ha)
	if err != nil {
		return err
	}
	owner, err := webSession(ctx, env.BaseURL, env.Accounts["owner"])
	if err != nil {
		return err
	}
	r.check("B03", "the owner opens all settings pages", func() (string, error) {
		for _, p := range settingsGET {
			got, err := status(ctx, rt, http.MethodGet, env.BaseURL+p, sessionHeader(owner), nil)
			if err != nil {
				return "", err
			}
			if got != 200 {
				return "", fmt.Errorf("%s: status %d", p, got)
			}
		}
		return fmt.Sprintf("%d pages", len(settingsGET)), nil
	})
	forbidden := func(string) int { return http.StatusForbidden }
	toLogin := func(string) int { return http.StatusSeeOther }
	report := func(who string, wrong []string, err error) error {
		if err == nil && len(wrong) > 0 {
			err = fmt.Errorf("%s: %s", who, strings.Join(wrong, ", "))
		}
		return err
	}
	for _, c := range []struct{ role, name string }{
		{"adult", "the second adult"}, {"child", "the child"},
	} {
		a := env.Accounts[c.role]
		r.check("B03", c.name+" signed in on the web can neither load nor change any setting", func() (string, error) {
			b, err := webSession(ctx, env.BaseURL, a)
			if err != nil {
				return "", err
			}
			wrong, err := everySettings(ctx, rt, env.BaseURL, func(string) http.Header { return sessionHeader(b) }, attempted(a.Password), forbidden)
			return fmt.Sprintf("%d paths return 403", len(settingsGET)+len(settingsPOST)), report(c.name, wrong, err)
		})
	}
	// A shared microphone is no person: it has no way to a browser session.
	r.check("B03", "the voice account cannot sign in to the web", func() (string, error) {
		if *voiceInvite == "" {
			return "", errors.New("the invitation to try is missing")
		}
		got, err := status(ctx, rt, http.MethodGet, *voiceInvite, nil, nil)
		if err == nil && got != http.StatusForbidden {
			err = fmt.Errorf("voice account invitation: status %d instead of 403", got)
		}
		return "the web refuses the invitation", err
	})
	r.check("B03", "personal tokens, even the owner's, do not open the settings", func() (string, error) {
		n := 0
		for _, role := range []string{"owner", "adult", "child", "voice"} {
			a := env.Accounts[role]
			if a.PAT == "" {
				return "", fmt.Errorf("the token of account %s is missing", role)
			}
			n++
			wrong, err := everySettings(ctx, rt, env.BaseURL, func(string) http.Header {
				return http.Header{"Authorization": {"Bearer " + a.PAT}, "Sec-Fetch-Site": {"same-origin"}}
			}, attempted(env.Accounts["owner"].Password), toLogin)
			if err := report(role, wrong, err); err != nil {
				return "", err
			}
		}
		return fmt.Sprintf("%d tokeny", n), nil
	})
	r.check("B03", "a signed-out visitor is sent to sign in", func() (string, error) {
		wrong, err := everySettings(ctx, rt, env.BaseURL, func(string) http.Header { return nil }, attempted(env.Accounts["owner"].Password), toLogin)
		return "", report("anonym", wrong, err)
	})
	r.check("B03", "another website cannot submit settings on the owner's behalf", func() (string, error) {
		h := sessionHeader(owner)
		h.Set("Sec-Fetch-Site", "cross-site")
		h.Set("Origin", "https://cizi.example.test")
		var open []string
		for _, p := range settingsPOST {
			got, err := status(ctx, rt, http.MethodPost, env.BaseURL+p, h, attempted(env.Accounts["owner"].Password))
			if err != nil {
				return "", err
			}
			if got != http.StatusForbidden {
				open = append(open, fmt.Sprintf("%s=%d", p, got))
			}
		}
		return "", report("foreign origin", open, nil)
	})
	return nil
}

// cmdWebPublic is what the tunnel would see (B02 and B03); it runs inside the
// network of the tunnel.
func cmdWebPublic(r *reporter, args []string) error {
	var step, target, answers, needles *string
	env, err := commonFlags("webpublic", args, func(f *flag.FlagSet) {
		needles = f.String("needles", "", "where to write the secret values")
		step = f.String("step", "", "on or off")
		target = f.String("target", "http://hub:8081", "public listener in the tunnel network")
		answers = f.String("answers", "", "where to store the answers")
	})
	if err != nil {
		return err
	}
	if err := keepAnswers(*answers); err != nil {
		return err
	}
	from, err := url.Parse(publicOrigin)
	if err != nil {
		return err
	}
	to, err := url.Parse(*target)
	if err != nil {
		return err
	}
	rt := rewrite{from: from, to: to, next: httpClient.Transport}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	owner := env.Accounts["owner"]
	attempted, err := enteredAttempt(*needles, "http://cizi.example.test:8123")
	if err != nil {
		return err
	}
	metadata := publicOrigin + "/.well-known/oauth-protected-resource/mcp"
	// The listener reads the settings every few seconds.
	answersWith := func(want int) error {
		return eventually(ctx, 45*time.Second, func() error {
			got, err := status(ctx, rt, http.MethodGet, metadata, nil, nil)
			if err == nil && got != want {
				err = fmt.Errorf("metadata of the public address: status %d instead of %d", got, want)
			}
			return err
		})
	}
	closed := func(header http.Header, paths []string) error {
		var open []string
		for _, p := range paths {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				got, err := status(ctx, rt, method, publicOrigin+p, header, attempted(owner.Password))
				if err != nil {
					return err
				}
				if got != http.StatusNotFound {
					open = append(open, fmt.Sprintf("%s %s=%d", method, p, got))
				}
			}
		}
		if len(open) > 0 {
			return errors.New("reachable paths: " + strings.Join(open, " "))
		}
		return nil
	}
	private := append(append([]string{}, internalPaths...), settingsGET...)
	private = append(private, settingsPOST...)
	switch *step {
	case "on":
		r.check("B02", "public listener: private paths return 404", func() (string, error) {
			if err := answersWith(200); err != nil {
				return "", err
			}
			return fmt.Sprintf("%d cest", len(private)), closed(nil, private)
		})
		r.check("B02", "public listener: sign-in and MCP work even when the tunnel is not connected", func() (string, error) {
			a := owner
			a.PAT = ""
			return realCall(ctx, publicOrigin, rt, a)
		})
		r.check("B03", "on the public address the settings do not exist, not even with a sign-in and a token", func() (string, error) {
			b, err := newBrowser(publicOrigin, rt)
			if err != nil {
				return "", err
			}
			p, err := b.get(ctx, "/oauth/login")
			if err != nil {
				return "", err
			}
			f, ok := loginForm(p, owner)
			if !ok {
				return "", fmt.Errorf("the sign-in form is missing (status %d)", p.Status)
			}
			if _, err := b.submit(ctx, p, f, first(f.Buttons)); err != nil {
				return "", err
			}
			header := sessionHeader(b)
			if header.Get("Cookie") == "" {
				return "", errors.New("public sign-in issued no session, the test would prove nothing")
			}
			all := append(append([]string{}, settingsGET...), settingsPOST...)
			if err := closed(header, all); err != nil {
				return "", err
			}
			header.Set("Authorization", "Bearer "+owner.PAT)
			return "", closed(header, all)
		})
	case "off":
		r.check("B02", "after turning off, the public listener returns 404 to everything", func() (string, error) {
			if err := answersWith(404); err != nil {
				return "", err
			}
			paths := append([]string{"/mcp", "/oauth/login", "/oauth/authorize", "/oauth/token", "/oauth/register",
				"/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource/mcp", "/static/app.css"}, private...)
			return fmt.Sprintf("%d cest", len(paths)), closed(nil, paths)
		})
	default:
		return fmt.Errorf("unknown step %q", *step)
	}
	return nil
}
