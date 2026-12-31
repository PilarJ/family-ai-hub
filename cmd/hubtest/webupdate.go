package main

// B04: the update is asked for through the web, as the owner would: sign in,
// open the page, send its form. The helper on the host is run by the script in
// between.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const updatePath = "/settings/update"

// The words of the update page for how an operation ended.
var updateResults = map[string]string{
	"ok":          "povedlo se",
	"rolled_back": "nepovedlo se, Hub jsme vrátili na předchozí verzi",
	"refused":     "odmítnuto",
}

func cmdWebUpdate(r *reporter, args []string) error {
	var step, version, installed, want, message, mode, from, to *string
	env, err := commonFlags("webupdate", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "check, install, not-offered, mode or result")
		version = f.String("version", "", "verze, o kterou jde")
		installed = f.String("installed", "", "version the page should show")
		want = f.String("want", "", "ok, rolled_back or refused (with -step result)")
		message = f.String("message", "", "text the result must contain")
		mode = f.String("mode", "", "manual or auto")
		from = f.String("from", "00:00", "start of the window")
		to = f.String("to", "23:59", "konec okna")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	owner := env.Accounts["owner"]
	b, err := webSession(ctx, env.BaseURL, owner)
	if err != nil {
		return err
	}
	switch *step {
	case "check":
		p, err := send(ctx, b, updatePath, updatePath+"/check", nil, "")
		return waiting(p, err)
	case "install":
		return b.pressUpdate(ctx, owner, *version)
	case "not-offered":
		return b.notOffered(ctx, owner, *version)
	case "mode":
		return b.chooseMode(ctx, owner, *mode, *from, *to)
	case "result":
		return b.updateResult(ctx, *want, *version, *installed, *message)
	}
	return fmt.Errorf("unknown step %q", *step)
}

// waiting requires the page that follows a request the Hub has taken.
func waiting(p *page, err error) error {
	switch {
	case err != nil:
		return err
	case p.Status != 200 || p.URL.Path != updatePath || !strings.Contains(p.Body, ">probíhá</span>"):
		return fmt.Errorf("the web did not accept the request (status %d, %s)", p.Status, p.URL.Path)
	}
	return nil
}

func (b *browser) offer(ctx context.Context, version string) (*page, form, error) {
	return b.openForm(ctx, updatePath, updatePath+"/install", map[string]string{"version": version})
}

// pressUpdate is the button: refused with a wrong password, taken with the
// right one.
func (b *browser) pressUpdate(ctx context.Context, owner Account, version string) error {
	p, f, err := b.offer(ctx, version)
	if err != nil {
		return fmt.Errorf("the page does not offer version %s: %w", version, err)
	}
	f.Values.Set("password", "spatne-heslo-123")
	if err := rejected(b.submit(ctx, p, f, first(f.Buttons))); err != nil {
		return fmt.Errorf("with a wrong password: %w", err)
	}
	f.Values.Set("password", owner.Password)
	return waiting(b.submit(ctx, p, f, first(f.Buttons)))
}

// notOffered requires that the page has no button for version and that a form
// made up for it is turned down.
func (b *browser) notOffered(ctx context.Context, owner Account, version string) error {
	p, err := b.get(ctx, updatePath)
	if err != nil {
		return err
	}
	if p.Status != 200 {
		return fmt.Errorf("updates page: status %d", p.Status)
	}
	if _, ok := findForm(p, updatePath+"/install", map[string]string{"version": version}); ok {
		return fmt.Errorf("the page offers version %s", version)
	}
	v := url.Values{"version": {version}, "password": {owner.Password}}
	return rejected(b.submit(ctx, p, ownForm(updatePath+"/install", v), nil))
}

func (b *browser) chooseMode(ctx context.Context, owner Account, mode, from, to string) error {
	p, f, err := b.openForm(ctx, updatePath, updatePath+"/window", nil)
	if err != nil {
		return err
	}
	f.Values.Set("mode", mode)
	f.Values.Set("window_start", from)
	f.Values.Set("window_end", to)
	// The page asks for the password only to turn the automatic mode on.
	if f.has("password") != "" && mode == "auto" {
		f.Values.Set("password", owner.Password)
	}
	if err := saved(b.submit(ctx, p, f, first(f.Buttons))); err != nil {
		return err
	}
	if p, f, err = b.openForm(ctx, updatePath, updatePath+"/window", nil); err != nil {
		return err
	}
	if f.Values.Get("mode") != mode || f.Values.Get("window_start") != from || f.Values.Get("window_end") != to {
		return fmt.Errorf("the page does not show the saved choice (status %d)", p.Status)
	}
	return nil
}

// updateResult reads what the page says about the last update and the version.
func (b *browser) updateResult(ctx context.Context, want, version, installed, message string) error {
	text, known := updateResults[want]
	if !known || version == "" || installed == "" {
		return errors.New("-want, -version or -installed is missing")
	}
	p, err := b.get(ctx, updatePath)
	if err != nil {
		return err
	}
	last := regexp.MustCompile(`<span class="tag [a-z]+">` + regexp.QuoteMeta(text) + `</span>\s*Aktualizace\s+` +
		regexp.QuoteMeta(version) + `\b`)
	switch {
	case p.Status != 200:
		return fmt.Errorf("updates page: status %d", p.Status)
	case strings.Contains(p.Body, ">probíhá</span>"):
		return errors.New("the page still shows a running operation")
	case !strings.Contains(p.Body, "Nainstalovaná verze: <strong>"+html.EscapeString(installed)+"</strong>"):
		return fmt.Errorf("the page does not show the installed version %s", installed)
	case !last.MatchString(p.Body):
		return fmt.Errorf("the page does not show the result “%s” of update %s", text, version)
	case message != "" && !strings.Contains(p.Body, html.EscapeString(message)):
		return fmt.Errorf("the page does not mention “%s”", message)
	}
	return nil
}
