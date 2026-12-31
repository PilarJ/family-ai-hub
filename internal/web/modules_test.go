package web

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/identity"
	"familyhub/internal/modules"
	"familyhub/internal/ops"
)

func init() {
	confirmedInline["/admin/principals/{name}/publish"] = "TestSharedDeviceShowsOnlyWhatWasChosen"
	unconfirmed["/settings/modules"] = "which modules run, not who may sign in"
	unconfirmed["/records/{id}/files"] = "content"
	unconfirmed["/files/{id}/delete"] = "content"
}

// moduleApp is the web over a made-up household with a real database.
func moduleApp(t *testing.T) (*app, *famtest.World) {
	return catalogApp(t, modules.Catalog)
}

func catalogApp(t *testing.T, c *ops.Catalog) (*app, *famtest.World) {
	w := famtest.New(t, c)
	f := newFake()
	f.users = w.IDs
	cfg := f.config()
	cfg.Accounts, cfg.Pool, cfg.Modules = identity.New(w.Pool), w.Pool, w.Runner
	return serveApp(t, f, cfg), w
}

// upload posts a form with files, as a browser does.
func (a *app) upload(user, path, field string, files map[string][]byte, kv ...string) string {
	a.t.Helper()
	var b bytes.Buffer
	m := multipart.NewWriter(&b)
	for i := 0; i+1 < len(kv); i += 2 {
		_ = m.WriteField(kv[i], kv[i+1])
	}
	for name, data := range files {
		p, err := m.CreateFormFile(field, name)
		if err != nil {
			a.t.Fatal(err)
		}
		_, _ = p.Write(data)
	}
	_ = m.Close()
	w := a.do(user, http.MethodPost, path, &b, "Content-Type", m.FormDataContentType())
	a.status(w, http.StatusSeeOther)
	return w.Header().Get("Location")
}

func TestModulePagesOpen(t *testing.T) {
	a, w := moduleApp(t)
	if to := a.get("adam", "/").Header().Get("Location"); to != "/today" {
		t.Errorf("first page %q", to)
	}
	for _, who := range []string{"adam", "bara", "dite", "cizi"} {
		a.status(a.get(who, "/today"), http.StatusOK)
		body := a.status(a.get(who, "/all"), http.StatusOK)
		if strings.Contains(body, "/settings/modules") != (who == "adam") {
			t.Errorf("%s: owner's links", who)
		}
		for _, m := range webModules {
			want := http.StatusOK
			if !w.Runner.May(t.Context(), w.IDs[who], m.Tool) {
				want = http.StatusNotFound
			}
			a.status(a.get(who, m.Href), want)
		}
	}
	a.status(a.get("bara", "/settings/modules"), http.StatusForbidden)
	a.status(a.get("panel", "/today"), http.StatusForbidden)
	a.status(a.get("adam", "/settings/modules"), http.StatusOK)
	a.status(a.post("adam", "/settings/modules"), http.StatusSeeOther) // all off
	for _, m := range webModules {
		want := http.StatusNotFound
		if !domain.KnownModule(m.Key) {
			want = http.StatusOK // reminders are always on
		}
		a.status(a.get("adam", m.Href), want)
	}
	a.status(a.get("adam", "/today"), http.StatusOK)
}

func TestSharedDeviceShowsOnlyWhatWasChosen(t *testing.T) {
	a, w := moduleApp(t)
	page := "/admin/principals/panel"
	a.status(a.get("adam", page), http.StatusOK)
	a.status(a.post("bara", page+"/publish", "module", domain.ModTodo), http.StatusForbidden)
	count := func() (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM publications`).Scan(&n))
		return n
	}
	// Without the password nothing changes.
	a.status(a.post("adam", page+"/publish", "module", domain.ModTodo), http.StatusOK)
	if count() != 0 {
		t.Fatal("published without a confirmation")
	}
	w2 := a.post("adam", page+"/publish", "module", domain.ModTodo, "password", ownerPass)
	a.status(w2, http.StatusSeeOther)
	want := 0
	if w.Runner.Catalog.Shows(domain.ModTodo, domain.ProfilePanel) {
		want = 1
	}
	if count() != want {
		t.Fatalf("%d publications, want %d", count(), want)
	}
	a.status(a.post("adam", page+"/publish", "password", ownerPass), http.StatusSeeOther)
	if count() != 0 {
		t.Fatal("still published")
	}
}
