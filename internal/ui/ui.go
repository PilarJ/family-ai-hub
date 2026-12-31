// Package ui renders the shared page layout. Pages of the management UI
// and the OAuth login/consent pages both use it.
package ui

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"time"
	_ "time/tzdata"

	"familyhub/internal/i18n"
	"familyhub/internal/invisible"
)

//go:embed templates/layout.html static
var files embed.FS

var location = time.UTC

// SetTimezone sets the display zone; storage stays in UTC.
func SetTimezone(name string) error {
	l, err := time.LoadLocation(name)
	if err != nil {
		return err
	}
	location = l
	return nil
}

// LocalTime formats t for people, in the display zone.
func LocalTime(t time.Time) string { return t.In(location).Format(i18n.T("2. 1. 2006 15:04")) }

// InDays says how far ahead a day is; only English bends "day" by the number.
func InDays(n int) string {
	if i18n.English && n == 1 {
		return "in 1 day"
	}
	return fmt.Sprintf(i18n.T("za %d dní"), n)
}

// Funcs are available in every page template.
var Funcs = template.FuncMap{
	// t translates a text that a template passes as an argument.
	"t":      i18n.T,
	"inDays": InDays,
	// seen is for every page where a person decides: each hidden character is
	// spelled out. listed is for lists that only lead there.
	"seen":   func(s string) string { return invisible.Show(strings.ReplaceAll(s, "\r\n", "\n")) },
	"listed": invisible.Readable,
	"local": func(v any) string {
		switch t := v.(type) {
		case time.Time:
			return LocalTime(t)
		case *time.Time:
			if t != nil {
				return LocalTime(*t)
			}
		}
		return "–"
	},
	// day writes 2027-02-15 the Czech way.
	"day": func(v any) string {
		text := fmt.Sprint(v)
		t, err := time.Parse(time.DateOnly, text)
		if err != nil {
			return text
		}
		return t.Format(i18n.T("2. 1. 2006"))
	},
	"year": func() int { return time.Now().In(location).Year() },
}

// Page is the data passed to layout.html. Body templates get .Data.
type Page struct {
	Title string
	User  string // display name, empty when not logged in
	Demo  bool
	Nav   string // active navigation key
	Flash string
	Error string
	Data  any
	// Banner points at something waiting for the reader; Refresh reloads the
	// page after that many seconds.
	Banner  *Banner
	Refresh int
	// Script is the one script of the page, a file under /static/.
	Script string
}

// Banner is a short notice with one link.
type Banner struct{ Text, Href, Link string }

// Parse combines the layout with page templates that define "content".
func Parse(src fs.FS, page string, more ...template.FuncMap) *template.Template {
	root := template.New("layout.html").Funcs(Funcs)
	for _, f := range more { // known before the page that calls them is read
		root.Funcs(f)
	}
	Add(root, files, "templates/layout.html")
	Add(root, src, page)
	return root
}

// Add parses one file of src into t, in the language of the installation.
func Add(t *template.Template, src fs.FS, name string) {
	raw, err := fs.ReadFile(src, name)
	if err != nil {
		panic(err)
	}
	if base := path.Base(name); base != t.Name() {
		t = t.New(base)
	}
	template.Must(t.Parse(i18n.Lines(string(raw))))
}

// Render buffers the page so a template error never yields half a document.
func Render(w http.ResponseWriter, t *template.Template, status int, p Page) {
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "layout.html", p); err != nil {
		slog.Error("render", "title", p.Title, "err", err)
		http.Error(w, i18n.T("Stránku se nepodařilo zobrazit."), http.StatusInternalServerError)
		return
	}
	SecurityHeaders(w)
	if p.Script != "" || p.Refresh > 0 {
		// Only pages with a script allow one, and only from here.
		h := w.Header()
		h.Set("Content-Security-Policy", h.Get("Content-Security-Policy")+"; script-src 'self'; connect-src 'self'")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = buf.WriteTo(w)
}

// SecurityHeaders forbids scripts, framing and caching of personal pages.
// form-action is left out on purpose: the OAuth consent form ends with a
// redirect to the client, which form-action would block in some browsers.
func SecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	// Not no-referrer: over plain HTTP it makes browsers send "Origin: null",
	// and the CSRF check would then refuse every form.
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
}

// Static serves the files under /static/.
func Static() http.Handler {
	sub, _ := fs.Sub(files, "static")
	plain := http.FileServerFS(sub)
	return http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if raw, err := fs.ReadFile(sub, r.URL.Path); i18n.English && err == nil && path.Ext(r.URL.Path) == ".js" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write([]byte(i18n.Lines(string(raw))))
			return
		}
		plain.ServeHTTP(w, r)
	}))
}
