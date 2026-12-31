package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// browser is a scripted user agent for the login, consent and approval forms.
type browser struct {
	hc   *http.Client
	base *url.URL
	// stopAt aborts a redirect chain at the client's callback URL.
	stopAt string
}

type page struct {
	URL      *url.URL
	Status   int
	Body     string
	Location string // set when a redirect to stopAt was intercepted
}

// rewrite sends requests for a public HTTPS origin to a local address while the
// cookie jar and the server keep seeing the public origin.
type rewrite struct {
	from, to *url.URL
	next     http.RoundTripper
}

func (w rewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	if w.from != nil && r.URL.Scheme == w.from.Scheme && r.URL.Host == w.from.Host {
		original := r
		r = r.Clone(r.Context())
		if r.Host == "" {
			r.Host = w.from.Host
		}
		r.URL.Scheme, r.URL.Host = w.to.Scheme, w.to.Host
		resp, err := w.next.RoundTrip(r)
		if resp != nil {
			resp.Request = original // forms and redirects stay on the public origin
		}
		return resp, err
	}
	return w.next.RoundTrip(r)
}

func newBrowser(base string, rt http.RoundTripper) (*browser, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if rt == nil {
		rt = httpClient.Transport
	}
	jar, _ := cookiejar.New(nil)
	b := &browser{base: u}
	b.hc = &http.Client{Jar: jar, Transport: rt, Timeout: 20 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if b.stopAt != "" && strings.HasPrefix(req.URL.String(), b.stopAt) {
				return http.ErrUseLastResponse
			}
			if len(via) > 10 {
				return errors.New("too many redirects")
			}
			return nil
		}}
	return b, nil
}

func (b *browser) send(req *http.Request) (*page, error) {
	resp, err := b.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: connection failed", req.Method, req.URL.Path)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	p := &page{URL: resp.Request.URL, Status: resp.StatusCode, Body: string(raw)}
	if loc := resp.Header.Get("Location"); loc != "" {
		if l, err := resp.Request.URL.Parse(loc); err == nil {
			p.Location = l.String()
		}
	}
	return p, nil
}

func (b *browser) get(ctx context.Context, ref string) (*page, error) {
	u, err := b.base.Parse(ref)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	return b.send(req)
}

type form struct {
	Action  string
	Method  string
	Values  url.Values
	Types   map[string]string // input name -> type
	Buttons []button
	Text    string
}

type button struct{ Name, Value, Label string }

var (
	reForm     = regexp.MustCompile(`(?is)<form\b([^>]*)>(.*?)</form>`)
	reInput    = regexp.MustCompile(`(?is)<input\b([^>]*)>`)
	reTextarea = regexp.MustCompile(`(?is)<textarea\b([^>]*)>(.*?)</textarea>`)
	reSelect   = regexp.MustCompile(`(?is)<select\b([^>]*)>(.*?)</select>`)
	reOption   = regexp.MustCompile(`(?is)<option\b([^>]*)>`)
	reButton   = regexp.MustCompile(`(?is)<button\b([^>]*)>(.*?)</button>`)
	reAttr     = regexp.MustCompile(`([a-zA-Z_:][-a-zA-Z0-9_:.]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+)))?`)
	reTags     = regexp.MustCompile(`(?s)<[^>]*>`)
)

func attrs(s string) map[string]string {
	m := map[string]string{}
	for _, a := range reAttr.FindAllStringSubmatch(s, -1) {
		m[strings.ToLower(a[1])] = html.UnescapeString(a[2] + a[3] + a[4])
	}
	return m
}

func text(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(reTags.ReplaceAllString(s, " "))), " ")
}

func parseForms(body string) []form {
	var out []form
	for _, m := range reForm.FindAllStringSubmatch(body, -1) {
		a := attrs(m[1])
		f := form{Action: a["action"], Method: strings.ToUpper(a["method"]), Values: url.Values{}, Types: map[string]string{}, Text: text(m[2])}
		for _, in := range reInput.FindAllStringSubmatch(m[2], -1) {
			ia := attrs(in[1])
			name, typ := ia["name"], strings.ToLower(ia["type"])
			if typ == "submit" {
				f.Buttons = append(f.Buttons, button{name, ia["value"], ia["value"]})
				continue
			}
			if name == "" {
				continue
			}
			if typ == "" {
				typ = "text"
			}
			f.Types[name] = typ
			if typ == "checkbox" || typ == "radio" {
				if _, checked := ia["checked"]; !checked {
					continue
				}
				if _, ok := ia["value"]; !ok {
					ia["value"] = "on"
				}
			}
			f.Values.Add(name, ia["value"])
		}
		for _, t := range reTextarea.FindAllStringSubmatch(m[2], -1) {
			if n := attrs(t[1])["name"]; n != "" {
				f.Types[n] = "textarea"
				f.Values.Set(n, html.UnescapeString(t[2]))
			}
		}
		for _, s := range reSelect.FindAllStringSubmatch(m[2], -1) {
			n := attrs(s[1])["name"]
			if n == "" {
				continue
			}
			f.Types[n] = "select"
			for i, o := range reOption.FindAllStringSubmatch(s[2], -1) {
				oa := attrs(o[1])
				if _, sel := oa["selected"]; sel || i == 0 {
					f.Values.Set(n, oa["value"])
				}
			}
		}
		for _, bt := range reButton.FindAllStringSubmatch(m[2], -1) {
			ba := attrs(bt[1])
			if strings.ToLower(ba["type"]) == "button" || strings.ToLower(ba["type"]) == "reset" {
				continue
			}
			f.Buttons = append(f.Buttons, button{ba["name"], ba["value"], text(bt[2])})
		}
		out = append(out, f)
	}
	return out
}

func (f form) has(typ string) string {
	for n, t := range f.Types {
		if t == typ {
			return n
		}
	}
	return ""
}

// submit posts a form as the browser would, optionally pressing a button.
func (b *browser) submit(ctx context.Context, from *page, f form, press *button) (*page, error) {
	u, err := from.URL.Parse(f.Action)
	if err != nil {
		return nil, err
	}
	v := url.Values{}
	for k, vs := range f.Values {
		v[k] = vs
	}
	if press != nil && press.Name != "" {
		v.Set(press.Name, press.Value)
	}
	var req *http.Request
	if f.Method == http.MethodPost {
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, u.String(), strings.NewReader(v.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", from.URL.Scheme+"://"+from.URL.Host)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	} else {
		u.RawQuery = v.Encode()
		req, err = http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
	}
	return b.send(req)
}

// loginForm returns the first form with a password field, filled in.
func loginForm(p *page, a Account) (form, bool) {
	for _, f := range parseForms(p.Body) {
		pw := f.has("password")
		if pw == "" {
			continue
		}
		for name, typ := range f.Types {
			if typ == "text" || typ == "email" {
				f.Values.Set(name, a.Name)
			}
		}
		f.Values.Set(pw, a.Password)
		return f, true
	}
	return form{}, false
}

// login signs the browser in through the HTML login page.
func (b *browser) login(ctx context.Context, a Account) (*page, error) {
	p, err := b.get(ctx, "/login")
	if err != nil {
		return nil, err
	}
	f, ok := loginForm(p, a)
	if !ok {
		return nil, fmt.Errorf("sign-in form not found (status %d)", p.Status)
	}
	p, err = b.submit(ctx, p, f, first(f.Buttons))
	if err != nil {
		return nil, err
	}
	if _, still := loginForm(p, a); still || p.Status >= 400 {
		return nil, fmt.Errorf("sign-in failed (status %d)", p.Status)
	}
	secretValue(a.Password)
	for _, c := range b.hc.Jar.Cookies(b.base) {
		sessionValue(c.Value)
	}
	return p, nil
}

func first(b []button) *button {
	if len(b) == 0 {
		return nil
	}
	return &b[0]
}

var reApprove = regexp.MustCompile(`(?i)povolit|schválit|souhlas|potvrdit|uložit|allow|approve|consent`)
var reDeny = regexp.MustCompile(`(?i)zamítnout|odmítnout|zrušit|nepovolit|deny|reject|cancel`)

// affirmative picks the confirming button of a form.
func affirmative(bs []button) *button {
	for i := range bs {
		s := bs[i].Label + " " + bs[i].Value
		if reApprove.MatchString(s) && !reDeny.MatchString(s) {
			return &bs[i]
		}
	}
	return nil
}

type tokenSet struct {
	Access     string
	Refresh    string
	ClientID   string
	ConsentSaw string // visible text of the consent page
}

func randomURL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// oauthLogin waits out the per-address rate limits of the authorization server,
// which a test run from one address can exhaust.
func oauthLogin(ctx context.Context, base string, rt http.RoundTripper, a Account, clientName string) (*tokenSet, error) {
	for attempt := 0; ; attempt++ {
		set, err := oauthFlow(ctx, base, rt, a, clientName)
		if err == nil || attempt >= 4 || !strings.Contains(err.Error(), "status 429") {
			return set, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(10 * time.Second):
		}
	}
}

// oauthFlow performs discovery, dynamic client registration, the
// authorization code flow with PKCE through the real login and consent forms
// and the token exchange. base is the origin the server advertises.
func oauthFlow(ctx context.Context, base string, rt http.RoundTripper, a Account, clientName string) (*tokenSet, error) {
	b, err := newBrowser(base, rt)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{Transport: b.hc.Transport, Timeout: 20 * time.Second}
	getJSON := func(u string, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return fmt.Errorf("metadata: connection failed")
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return fmt.Errorf("metadata %s: status %d", req.URL.Path, resp.StatusCode)
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	var res struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	if err := getJSON(base+"/.well-known/oauth-protected-resource/mcp", &res); err != nil {
		return nil, err
	}
	if len(res.Servers) == 0 {
		return nil, errors.New("the resource metadata name no authorization server")
	}
	var as struct {
		Issuer       string   `json:"issuer"`
		Authorize    string   `json:"authorization_endpoint"`
		Token        string   `json:"token_endpoint"`
		Registration string   `json:"registration_endpoint"`
		Challenges   []string `json:"code_challenge_methods_supported"`
	}
	if err := getJSON(strings.TrimRight(res.Servers[0], "/")+"/.well-known/oauth-authorization-server", &as); err != nil {
		return nil, err
	}
	redirect := "http://127.0.0.1:53999/callback"
	reg, _ := json.Marshal(map[string]any{"client_name": clientName, "redirect_uris": []string{redirect},
		"token_endpoint_auth_method": "none", "grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, as.Registration, strings.NewReader(string(reg)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, errors.New("client registration: connection failed")
	}
	var cl struct {
		ID string `json:"client_id"`
	}
	err = json.NewDecoder(resp.Body).Decode(&cl)
	resp.Body.Close()
	if err != nil || cl.ID == "" {
		return nil, fmt.Errorf("client registration: status %d", resp.StatusCode)
	}
	verifier, state := randomURL(48), randomURL(16)
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"response_type": {"code"}, "client_id": {cl.ID}, "redirect_uri": {redirect}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {res.Resource}}
	b.stopAt = redirect
	p, err := b.get(ctx, as.Authorize+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if f, ok := loginForm(p, a); ok {
		if p, err = b.submit(ctx, p, f, first(f.Buttons)); err != nil {
			return nil, err
		}
	}
	set := &tokenSet{ClientID: cl.ID}
	if !strings.HasPrefix(p.Location, redirect) {
		set.ConsentSaw = text(p.Body)
		var sent bool
		for _, f := range parseForms(p.Body) {
			btn := affirmative(f.Buttons)
			if f.Method != http.MethodPost || btn == nil {
				continue
			}
			// Giving access is confirmed with the password.
			if pw := f.has("password"); pw != "" {
				f.Values.Set(pw, a.Password)
			}
			if p, err = b.submit(ctx, p, f, btn); err != nil {
				return nil, err
			}
			sent = true
			break
		}
		if !sent {
			return nil, fmt.Errorf("consent form not found (status %d, %s)", p.Status, p.URL.Path)
		}
	}
	if !strings.HasPrefix(p.Location, redirect) {
		return nil, fmt.Errorf("authorization did not redirect back to the client (status %d, %s)", p.Status, p.URL.Path)
	}
	back, err := url.Parse(p.Location)
	if err != nil {
		return nil, err
	}
	if back.Query().Get("state") != state || back.Query().Get("code") == "" {
		return nil, fmt.Errorf("authorization response without a code or with a wrong state (error=%s)", back.Query().Get("error"))
	}
	if iss := back.Query().Get("iss"); iss != as.Issuer {
		return nil, errors.New("the authorization response does not carry the right iss")
	}
	v := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {redirect},
		"client_id": {cl.ID}, "code_verifier": {verifier}, "resource": {res.Resource}}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, as.Token, strings.NewReader(v.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err = hc.Do(req)
	if err != nil {
		return nil, errors.New("code exchange: connection failed")
	}
	defer resp.Body.Close()
	var tok struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.Access == "" {
		return nil, fmt.Errorf("code exchange: status %d", resp.StatusCode)
	}
	set.Access, set.Refresh = sessionValue(tok.Access), sessionValue(tok.Refresh)
	return set, nil
}
