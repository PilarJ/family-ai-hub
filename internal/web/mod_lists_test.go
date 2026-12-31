package web

import (
	"html"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/lists"
)

func init() {
	for _, p := range []string{"/lists", "/lists/{id}/add", "/lists/{id}/check", "/lists/{id}/uncheck", "/lists/{id}/undo",
		"/lists/{id}/merge", "/lists/{id}/settings", "/list-items/{id}", "/list-items/{id}/remove"} {
		unconfirmed[p] = "content of a shopping list"
	}
}

func TestListsWeb(t *testing.T) {
	a, w := moduleApp(t)
	empty := a.status(a.get("adam", "/lists"), http.StatusOK)
	has(t, empty, "<details open><summary>Nový seznam</summary>", "Založte první tlačítkem Nový seznam.")
	lacks(t, empty, "na nákup něco přidáte")
	to := a.post("adam", "/lists", "name", "Nákup <b>", "space", "family", "key", "k1")
	a.status(to, http.StatusSeeOther)
	page := strings.TrimSuffix(to.Header().Get("Location"), "?msg=saved")
	id := strings.TrimPrefix(page, "/lists/")

	a.status(a.post("adam", page+"/add", "text", "2 l mléka, rohlíky 10 ks, mléko, půl kila mouky", "key", "k2"), http.StatusSeeOther)
	get := func() lists.List { return famtest.Do[lists.List](w, "adam", "list_get", famtest.Args{"id": id}) }
	l := get()
	if l.Open != 4 || l.Items[0].Summary != "mléka (2 l)" {
		t.Fatalf("added: %s", l.Text())
	}
	body := a.status(a.get("dite", page), http.StatusOK)
	for _, want := range []string{"mléka (2 l)", "mouky (0,5 kg)", page + "/check", "Nákup &lt;b&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if strings.Contains(body, page+"/settings") {
		t.Error("a child may not rename the list")
	}
	if today := a.status(a.get("adam", "/today"), http.StatusOK); !strings.Contains(today, "4 věci") {
		t.Error("today card")
	}
	milk := l.Items[0].ID
	a.status(a.post("dite", page+"/check", "id", milk), http.StatusSeeOther)
	if get().Open != 3 {
		t.Fatal("not checked")
	}
	// Nothing to take back yet, so no button; then one for what was bought.
	lacks(t, body, "Vrátit naposledy")
	body = a.status(a.get("dite", page), http.StatusOK)
	has(t, body, "Vrátit naposledy koupené nebo odstraněné")
	a.status(a.post("dite", page+"/undo", sent(t, body, page+"/undo", "")...), http.StatusSeeOther)
	a.status(a.post("adam", page+"/check", "id", milk), http.StatusSeeOther)
	a.status(a.post("adam", page+"/uncheck", "id", milk), http.StatusSeeOther)
	if get().Open != 4 {
		t.Fatal("not returned")
	}

	// The two milks are offered for joining, not joined by themselves.
	if body = a.status(a.get("adam", page), http.StatusOK); !strings.Contains(body, "Podobné položky") {
		t.Error("no offer")
	}

	item := "/list-items/" + milk
	body = a.status(a.get("adam", item), http.StatusOK)
	version := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(body)[1]
	a.status(a.post("adam", item, "version", version, "name", "mléka", "quantity", "1,5", "unit", "l", "section", "Mléčné", "note", ""), http.StatusSeeOther)
	a.status(a.post("adam", item, "version", version, "name", "mléka", "quantity", "3", "unit", "l"), http.StatusConflict)
	if body = a.status(a.get("adam", page), http.StatusOK); !strings.Contains(body, "<h2>Mléčné</h2>") || !strings.Contains(body, "mléka (1,5 l)") {
		t.Error("section")
	}
	a.status(a.post("adam", item+"/remove"), http.StatusSeeOther)
	if get().Open != 3 {
		t.Fatal("not removed")
	}
	if body = a.status(a.get("adam", page+"/history"), http.StatusOK); !strings.Contains(body, "odstraněno") {
		t.Error("history")
	}
	for _, p := range []string{page, page + "/history", item} {
		a.status(a.get("cizi", p), http.StatusNotFound)
	}
	a.status(a.post("cizi", page+"/add", "text", "x"), http.StatusNotFound)
	a.status(a.post("dite", page+"/settings", "version", "1", "name", "x"), http.StatusForbidden)

	a.status(a.post("adam", page+"/add", "text", "chléb, chléb žitný", "key", "k4"), http.StatusSeeOther)
	if body = a.status(a.get("adam", page), http.StatusOK); !strings.Contains(body, "Podobné položky") {
		t.Fatal("no offer to merge")
	}
	var ids []string
	for _, i := range get().Items {
		if strings.HasPrefix(i.Title, "chléb") {
			ids = append(ids, "id", i.ID)
		}
	}
	a.status(a.post("adam", page+"/merge", ids...), http.StatusSeeOther)
	a.status(a.post("adam", page+"/settings", "version", "1", "archived", "1"), http.StatusSeeOther)
	if body = a.status(a.get("adam", "/lists?archived=1"), http.StatusOK); !strings.Contains(body, page) {
		t.Error("archive")
	}
}

// sent are the fields a form of the page would send now.
func sent(t *testing.T, page, action, id string) []string {
	t.Helper()
	for _, form := range postForms.FindAllString(page, -1) {
		if !strings.Contains(form, `action="`+action+`"`) || id != "" && !strings.Contains(form, `value="`+id+`"`) {
			continue
		}
		var kv []string
		for _, f := range hidden.FindAllStringSubmatch(form, -1) {
			kv = append(kv, f[1], html.UnescapeString(f[2]))
		}
		return kv
	}
	t.Fatalf("no form %s", action)
	return nil
}

// A button pressed on an old page and delivered last does not undo what was
// done since; the person is shown how things stand.
func TestLateShoppingFormDoesNotWin(t *testing.T) {
	a, w := moduleApp(t)
	to := a.post("adam", "/lists", "name", "Nákup", "space", "family", "key", "k1")
	a.status(to, http.StatusSeeOther)
	page := strings.Split(to.Header().Get("Location"), "?")[0]
	a.status(a.post("adam", page+"/add", "text", "mléko", "key", "k2"), http.StatusSeeOther)
	get := func() lists.List {
		return famtest.Do[lists.List](w, "adam", "list_get", famtest.Args{"id": strings.TrimPrefix(page, "/lists/")})
	}
	milk := get().Items[0].ID
	show := func() string { return a.status(a.get("adam", page), http.StatusOK) }
	press := func(path string, kv []string, want int) string {
		t.Helper()
		return a.status(a.post("adam", path, kv...), want)
	}
	state := func() string { return get().Items[0].State }

	open := show()
	lateCheck := sent(t, show(), page+"/check", milk) // never delivered until the end
	press(page+"/check", sent(t, open, page+"/check", milk), http.StatusSeeOther)
	bought := show()
	lateUncheck, lateUndo := sent(t, bought, page+"/uncheck", milk), sent(t, bought, page+"/undo", "")

	// Somebody else returns it and buys it again.
	w.SetClock("2026-12-30 19:05")
	press(page+"/uncheck", sent(t, show(), page+"/uncheck", milk), http.StatusSeeOther)
	press(page+"/check", sent(t, show(), page+"/check", milk), http.StatusSeeOther)

	if body := press(page+"/uncheck", lateUncheck, http.StatusConflict); !strings.Contains(body, "mléko") || state() != lists.Bought {
		t.Errorf("late return: %s", state())
	}
	press(page+"/undo", lateUndo, http.StatusConflict)
	if state() != lists.Bought {
		t.Errorf("late undo: %s", state())
	}
	press(page+"/uncheck", sent(t, show(), page+"/uncheck", milk), http.StatusSeeOther)
	press(page+"/check", lateCheck, http.StatusConflict)
	if state() != lists.Open {
		t.Errorf("late tick: %s", state())
	}
	// The same button delivered twice is answered twice alike.
	once := sent(t, show(), page+"/check", milk)
	press(page+"/check", once, http.StatusSeeOther)
	press(page+"/check", once, http.StatusSeeOther)
	if !slices.Contains(once, "request_id") {
		t.Error("no key")
	}
}
