package web

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/todo"
)

// shownForm returns the fields of the form that posts to action, as a browser
// would send them.
func shownForm(t *testing.T, page, action string) (kv []string) {
	t.Helper()
	form := regexp.MustCompile(`(?s)<form[^>]*action="` + regexp.QuoteMeta(action) + `".*?</form>`).FindString(page)
	if form == "" {
		t.Fatalf("no form posting to %s", action)
	}
	for _, m := range regexp.MustCompile(`type="hidden" name="([^"]+)" value="([^"]*)"`).FindAllStringSubmatch(form, -1) {
		kv = append(kv, m[1], m[2])
	}
	return kv
}

const changedMeanwhile = "Mezitím to někdo změnil"

// A button confirms what was on the screen, not what somebody made of it since (S34).
func TestStaleShoppingButtons(t *testing.T) {
	a, w := moduleApp(t)
	added := famtest.Do[lists.Added](w, "adam", "list_item_add", famtest.Args{"items": []famtest.Args{{"text": "1 l mléka"}}})
	page, item := "/lists/"+added.ListID, added.Added[0].ID
	shown := a.status(a.get("adam", page), http.StatusOK)
	check := shownForm(t, shown, page+"/check")
	remove := shownForm(t, a.status(a.get("adam", "/list-items/"+item), http.StatusOK), "/list-items/"+item+"/remove")

	famtest.Do[lists.Added](w, "bara", "list_item_add", famtest.Args{"items": []famtest.Args{{"text": "4 l mléka"}}})
	for _, b := range []struct {
		path, fresh string
		kv          []string
	}{{page + "/check", "mléka (5 l)", check}, {"/list-items/" + item + "/remove", `value="5"`, remove}} {
		path := b.path
		body := a.status(a.post("adam", path, b.kv...), http.StatusConflict)
		if !strings.Contains(body, changedMeanwhile) || !strings.Contains(body, b.fresh) {
			t.Errorf("%s: no message with the fresh state: %s", path, body)
		}
	}
	// The fresh page confirms what it shows.
	fresh := a.status(a.get("adam", page), http.StatusOK)
	a.status(a.post("adam", page+"/check", shownForm(t, fresh, page+"/check")...), http.StatusSeeOther)

	// Joining confirms the amounts that were offered.
	famtest.Do[lists.Added](w, "adam", "list_item_add", famtest.Args{"items": []famtest.Args{{"text": "chléb"}, {"text": "chléb žitný"}}})
	merge := shownForm(t, a.status(a.get("adam", page), http.StatusOK), page+"/merge")
	famtest.Do[lists.Added](w, "bara", "list_item_add", famtest.Args{"items": []famtest.Args{{"text": "chléb žitný", "note": ""}}})
	l := famtest.Do[lists.List](w, "adam", "list_get", famtest.Args{"id": added.ListID})
	for _, i := range l.Items {
		if i.Title == "chléb žitný" {
			famtest.Do[lists.Item](w, "bara", "list_item_update", famtest.Args{"id": i.ID, "version": i.Version, "quantity": 3})
		}
	}
	if body := a.status(a.post("adam", page+"/merge", merge...), http.StatusConflict); !strings.Contains(body, changedMeanwhile) {
		t.Error("merge of a stale offer")
	}
}

func TestStaleTaskButtons(t *testing.T) {
	a, w := moduleApp(t)
	saved := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Koupit mléko", "due": "20:00", "space": "family"})
	path := "/todos/" + saved.ID
	complete := path + "/complete"
	forms := map[string][]string{}
	for name, page := range map[string]string{"today": "/today", "list": "/todos?view=today", "week": "/todos?view=week",
		"open": "/todos?view=open", "detail": path} {
		forms[name] = shownForm(t, a.status(a.get("adam", page), http.StatusOK), complete)
	}
	change := func(title string) {
		t.Helper()
		now := famtest.Do[todo.Saved](w, "bara", "todo_get", famtest.Args{"id": saved.ID})
		famtest.Do[todo.Saved](w, "bara", "todo_update", famtest.Args{"id": saved.ID, "version": now.Version, "title": title})
	}
	change("Koupit pět litrů mléka")
	stale := func(route string, kv []string) {
		t.Helper()
		body := a.status(a.post("adam", route, kv...), http.StatusConflict)
		if !strings.Contains(body, changedMeanwhile) || !strings.Contains(body, "pět litrů") {
			t.Errorf("%s: no message with the fresh state", route)
		}
	}
	for _, kv := range forms {
		stale(complete, kv)
	}
	detail := a.status(a.get("adam", path), http.StatusOK)
	a.status(a.post("adam", complete, shownForm(t, detail, complete)...), http.StatusSeeOther)

	reopen := shownForm(t, a.status(a.get("adam", path), http.StatusOK), path+"/reopen")
	famtest.Do[todo.Saved](w, "bara", "todo_reopen", famtest.Args{"id": saved.ID})
	stale(path+"/reopen", reopen)

	cancel := shownForm(t, a.status(a.get("adam", path), http.StatusOK), path+"/cancel")
	change("Koupit pět litrů mléka dnes")
	stale(path+"/cancel", append(cancel, "sure", "1"))

	series := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Popelnice", "due": "2026-12-30", "space": "family",
		"repeat": famtest.Args{"freq": "weekly"}})
	path = "/todos/" + series.ID
	skip := shownForm(t, a.status(a.get("adam", path), http.StatusOK), path+"/skip")
	famtest.Do[todo.Saved](w, "bara", "todo_update", famtest.Args{"id": series.ID, "version": series.Version, "title": "Popelnice a pět litrů"})
	stale(path+"/skip", skip)
}
