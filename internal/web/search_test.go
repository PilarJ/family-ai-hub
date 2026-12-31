package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"familyhub/internal/czech"
	"familyhub/internal/domain"
)

// Matches makes the fake memories a search source.
func (f *fake) Matches(_ context.Context, id *domain.Identity, q domain.SearchQuery) ([]domain.SearchHit, error) {
	query := czech.NewQuery(q.Text, 8)
	var hits []domain.SearchHit
	for _, key := range []string{"m-trip", "m-idea", "m-gift", "m-new"} {
		m, err := f.visible(id, key)
		if err == nil && len(query.Terms()) > 0 && (q.Space == "" || q.Space == m.Space) && strings.Contains(strings.ToLower(m.Text), strings.ToLower(q.Text)) {
			hits = append(hits, domain.SearchHit{Kind: domain.HitMemory, ID: m.ID, Space: m.Space, Text: m.Text, At: m.UpdatedAt})
		}
	}
	return hits, nil
}

type answer struct {
	Items                        []struct{ Href, Text, Meta, When string }
	Notice, Href, Message, Error string
}

func (a *app) ask(user, path string, want int, kv ...string) answer {
	a.t.Helper()
	form := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		form.Add(kv[i], kv[i+1])
	}
	w := a.do(user, http.MethodPost, path, strings.NewReader(form.Encode()), "Accept", "application/json")
	body := a.status(w, want)
	var out answer
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		a.t.Fatalf("content type %s: %.200s", ct, body)
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		a.t.Fatal(err, body)
	}
	return out
}

func TestSearchBoxOnEveryPage(t *testing.T) {
	a := newApp(t)
	for _, path := range []string{"/memories", "/tasks", "/connections"} {
		w := a.get("adam", path)
		body := a.status(w, 200)
		for _, want := range []string{`action="/search"`, `method="post"`, `role="combobox"`, `role="listbox"`, `src="/static/search.js"`, `data-save`} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %s", path, want)
			}
		}
		csp := w.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "script-src 'self'") || !strings.Contains(csp, "connect-src 'self'") || strings.Contains(csp, "unsafe") {
			t.Errorf("%s: policy %q", path, csp)
		}
	}
}

func TestSearch(t *testing.T) {
	a := newApp(t)
	got := a.ask("adam", "/search", 200, "q", "dárek")
	if len(got.Items) == 0 || !strings.HasPrefix(got.Items[0].Href, "/memories/") || !strings.HasPrefix(got.Items[0].Meta, "Poznámka") {
		t.Fatalf("%+v", got)
	}
	for q, want := range map[string]string{
		"":                       "Napište",
		"   ":                    "Napište",
		"a i":                    "konkrétnější",
		"zzzz":                   "Nic jsme nenašli",
		strings.Repeat("a", 201): "200 znaků",
	} {
		if got := a.ask("adam", "/search", 200, "q", q); len(got.Items) != 0 || !strings.Contains(got.Notice, want) {
			t.Errorf("%.20q: %+v", q, got)
		}
	}
	// Another member sees nothing of it.
	for _, item := range a.ask("nina", "/search", 200, "q", "dárek").Items {
		t.Errorf("leak to a child: %+v", item)
	}
	// Without scripts: an ordinary form and a results page, the query in no address.
	body := a.status(a.post("adam", "/search", "q", "dárek"), 200)
	for _, want := range []string{`value="dárek"`, `href="/memories/`, `action="/search/save"`, "Uložit jako soukromou poznámku"} {
		if !strings.Contains(body, want) {
			t.Errorf("results page lacks %s", want)
		}
	}
	a.status(a.get("adam", "/search"), 200)
	// The results page can be narrowed to one space.
	if !strings.Contains(body, `<select id="space" name="space">`) {
		t.Error("no space filter", body)
	}
	body = a.status(a.post("adam", "/search", "q", "dárek", "space", "family"), 200)
	if strings.Contains(body, `href="/memories/m-gift`) || !strings.Contains(body, `value="family" selected`) {
		t.Error("filter not applied", body)
	}
	// The list of notes has no text field of its own, only the space filter.
	body = a.status(a.get("adam", "/memories?space=family"), 200)
	if strings.Count(body, `type="search"`) != 1 || !strings.Contains(body, `<select id="space" name="space">`) || strings.Contains(body, `href="/memories/m-gift"`) {
		t.Error("list", body)
	}
	if got := a.ask("adam", "/search", 200, "q", "dárek"); got.Items[0].When == "" || strings.Contains(got.Items[0].Meta, got.Items[0].When) {
		t.Errorf("date: %+v", got.Items[0])
	}
	a.unchanged()
}

func TestSearchSave(t *testing.T) {
	a := newApp(t)
	got := a.ask("adam", "/search/save", 200, "text", "  koupit mléko ")
	if got.Href != "/memories/m-new" || got.Message == "" || a.f.memories["m-new"].Text != "koupit mléko" || a.f.memories["m-new"].SpaceID != "p-adam" {
		t.Fatalf("%+v %+v", got, a.f.memories["m-new"])
	}
	// Without a private space there is nowhere to keep a note.
	a.ask("nina", "/search/save", http.StatusForbidden, "text", "moje věc")
	a.f.writes = nil
	for _, bad := range []string{"", "  ", strings.Repeat("a", domain.MaxMemoryRunes+1)} {
		status := http.StatusBadRequest
		if len(bad) > domain.MaxMemoryRunes {
			status = http.StatusRequestEntityTooLarge
		}
		if got := a.ask("adam", "/search/save", status, "text", bad); got.Error == "" {
			t.Error("no reason", got)
		}
	}
	w := a.post("adam", "/search/save", "text", "bez skriptu")
	a.status(w, http.StatusSeeOther)
	if w.Header().Get("Location") != "/memories/m-new?msg=saved" {
		t.Error(w.Header().Get("Location"))
	}
}

func TestSearchRefusals(t *testing.T) {
	a := newApp(t)
	// An expired session gets an answer the script can read, not a redirect.
	for _, path := range []string{"/search", "/search/save"} {
		if got := a.ask("nobody", path, http.StatusUnauthorized, "q", "x", "text", "x"); got.Error == "" {
			t.Error("no message", got)
		}
		for _, h := range [][]string{{"Sec-Fetch-Site", "cross-site"}, {"Origin", "https://evil.example"}} {
			a.status(a.do("adam", http.MethodPost, path, strings.NewReader("q=x&text=x"), h...), http.StatusForbidden)
		}
		a.status(a.get("kuchyn", "/search"), http.StatusForbidden)
	}
	a.unchanged()
}
