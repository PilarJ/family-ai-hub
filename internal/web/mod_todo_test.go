package web

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

func init() {
	for _, route := range []string{"/todos", "/todos/{id}", "/todos/{id}/complete", "/todos/{id}/snooze",
		"/todos/{id}/skip", "/todos/{id}/reopen", "/todos/{id}/cancel"} {
		unconfirmed[route] = "content"
	}
}

// created returns the path of the task a form led to.
func created(t *testing.T, a *app, user string, kv ...string) string {
	t.Helper()
	w := a.post(user, "/todos", kv...)
	a.status(w, http.StatusSeeOther)
	path, _, _ := strings.Cut(w.Header().Get("Location"), "?")
	return path
}

func taskCount(w *famtest.World) (n int) {
	w.Must(w.Pool.QueryRow(w.T.Context(), `SELECT count(*) FROM todos`).Scan(&n))
	return n
}

func TestTodoQuickAddAndViews(t *testing.T) {
	a, w := moduleApp(t)
	quick := []string{"key", "web-quick-1", "title", "Koupit mléko", "date", "2026-12-30", "time", "20:00", "space", "private:adam", "remind_before", ""}
	path := created(t, a, "adam", quick...)
	// Pressing twice makes one task.
	if again := created(t, a, "adam", quick...); again != path || taskCount(w) != 1 {
		t.Errorf("repeated form made %d tasks", taskCount(w))
	}
	detail := a.status(a.get("adam", path), http.StatusOK)
	has(t, detail, "Koupit mléko", "jen vy", "založeno", "/notices/settings", "Odložit upozornění")
	a.status(a.get("bara", path), http.StatusNotFound)

	today := a.status(a.get("adam", "/today"), http.StatusOK)
	has(t, today, "Koupit mléko", "Moje", `action="`+path+`/complete"`, "Rychle přidat úkol")
	lacks(t, a.status(a.get("bara", "/today"), http.StatusOK), "Koupit mléko")
	for _, view := range []string{"today", "week", "open"} {
		has(t, a.status(a.get("adam", "/todos?view="+view), http.StatusOK), "Koupit mléko")
	}
	a.status(a.get("adam", "/todos?view=week&everyone=1"), http.StatusOK)

	done := a.post("adam", path+"/complete", "back", "/today")
	a.status(done, http.StatusSeeOther)
	if to := done.Header().Get("Location"); to != "/today?msg=todo_done" {
		t.Errorf("after done %q", to)
	}
	has(t, a.status(a.get("adam", "/todos?view=done"), http.StatusOK), "Koupit mléko", "splněno: Adam")
	lacks(t, a.status(a.get("adam", "/todos?view=open"), http.StatusOK), "Koupit mléko")
	// An address outside the lists is not followed.
	a.status(a.post("adam", path+"/reopen", "back", "https://example.invalid/"), http.StatusSeeOther)

	// A refused form keeps what was written.
	bad := a.status(a.post("adam", "/todos", "key", "web-quick-2", "title", "Chybný úkol", "date", "2026-13-40", "space", "private:adam"), http.StatusBadRequest)
	has(t, bad, `value="Chybný úkol"`)
}

func TestTodoTemplatesOnlyPrefill(t *testing.T) {
	a, w := moduleApp(t)
	has(t, a.status(a.get("adam", "/todos/templates"), http.StatusOK), "Svoz odpadu", "Péče o psa", "Věci na kroužky", "Přezutí pneumatik", "Výměna filtru")
	for _, tpl := range taskTemplates {
		body := a.status(a.get("adam", "/todos/new?template="+tpl.Key), http.StatusOK)
		has(t, body, `value="`+tpl.fields.Get("title")+`"`, `value="family" selected`)
	}
	if taskCount(w) != 0 {
		t.Fatal("a template made a task by itself")
	}
	// Each template can be saved as it is.
	for _, tpl := range taskTemplates {
		values := tpl.values()
		values.Set("space", "family")
		values.Set("key", "web-"+tpl.Key)
		var kv []string
		for k, list := range values {
			for _, s := range list {
				kv = append(kv, k, s)
			}
		}
		created(t, a, "adam", kv...)
	}
	var titles int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(DISTINCT title) FROM objects WHERE kind='todo'`).Scan(&titles))
	if titles != len(taskTemplates) {
		t.Errorf("%d different tasks", titles)
	}
}

func TestTodoEachAloneAndChild(t *testing.T) {
	a, w := moduleApp(t)
	has(t, a.status(a.get("adam", "/todos/new"), http.StatusOK), "Soukromé", "vidí Adam", "Dítě")
	path := created(t, a, "adam", "title", "Uklidit pokoj", "date", "2026-12-31", "space", "family",
		"assignees", "bara", "assignees", "dite", "everyone", "1")
	child := a.status(a.get("dite", path), http.StatusOK)
	has(t, child, "Uklidit pokoj", path+"/complete")
	lacks(t, child, "/todos/edit/", path+"/cancel", path+"/skip", "Hotovo za:", `type="file"`)
	has(t, a.status(a.get("adam", path), http.StatusOK), "Hotovo za: Dítě", "Hotovo za: Bára", "/todos/edit/")
	a.status(a.get("dite", strings.Replace(path, "/todos/", "/todos/edit/", 1)), http.StatusForbidden)
	a.status(a.post("dite", path+"/cancel", "sure", "1"), http.StatusForbidden)
	a.status(a.post("dite", path+"/complete", "person", "bara"), http.StatusForbidden)

	a.status(a.post("dite", path+"/complete"), http.StatusSeeOther)
	lacks(t, a.status(a.get("dite", path), http.StatusOK), `name="done_on"`)
	a.status(a.post("adam", path+"/complete", "person", "bara"), http.StatusSeeOther)
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", famtest.Args{"id": strings.TrimPrefix(path, "/todos/")})
	if got.Status != todo.Done {
		t.Errorf("status %s", got.Status)
	}
	a.status(a.post("adam", path+"/cancel"), http.StatusBadRequest) // not ticked
}

func TestTodoEditConflictKeepsInput(t *testing.T) {
	a, w := moduleApp(t)
	path := created(t, a, "adam", "title", "Zalít kytky", "date", "2026-12-31", "space", "family", "note", "původní")
	taskID := strings.TrimPrefix(path, "/todos/")
	edit := "/todos/edit/" + taskID
	page := a.status(a.get("adam", edit), http.StatusOK)
	old := url.Values{}
	for i, kv := 0, hiddenFields(page); i+1 < len(kv); i += 2 {
		old.Add(kv[i], kv[i+1])
	}
	send := func(title, note, version string) []string {
		kv := []string{"title", title, "note", note, "date", "2026-12-31", "priority", "normal", "everyone", "", "version", version}
		for k := range old {
			if strings.HasPrefix(k, "was_") {
				kv = append(kv, k, old.Get(k))
			}
		}
		return kv
	}
	// Somebody else changes the note meanwhile.
	famtest.Do[todo.Saved](w, "bara", "todo_update", famtest.Args{"id": taskID, "version": 1, "note": "od Báry"})
	body := a.status(a.post("adam", path, send("Zalít všechny kytky", "původní", old.Get("version"))...), http.StatusConflict)
	has(t, body, "někdo změnil", `value="Zalít všechny kytky"`, "od Báry", `name="version" value="2"`)
	// Sending again writes only what this person changed.
	a.status(a.post("adam", path, "title", "Zalít všechny kytky", "note", "od Báry", "date", "2026-12-31", "priority", "normal", "version", "2",
		"was_title", "Zalít kytky", "was_note", "od Báry", "was_date", "2026-12-31", "was_priority", "normal"), http.StatusSeeOther)
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", famtest.Args{"id": taskID})
	if got.Title != "Zalít všechny kytky" || got.Note != "od Báry" {
		t.Errorf("stored %q %q", got.Title, got.Note)
	}
}

// What a private task's form does not show stays as it is.
func TestTodoEditUnchangedSavesNothing(t *testing.T) {
	a, w := moduleApp(t)
	path := created(t, a, "adam", "title", "Zavolat", "date", "2026-12-31", "time", "10:00", "space", "private:adam")
	taskID := strings.TrimPrefix(path, "/todos/")
	page := a.status(a.get("adam", "/todos/edit/"+taskID), http.StatusOK)
	kv := append(hiddenFields(page), "title", "Zavolat", "date", "2026-12-31", "time", "10:00", "priority", "normal", "remind_before", "0", "note", "")
	a.status(a.post("adam", path, kv...), http.StatusSeeOther)
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", famtest.Args{"id": taskID}); got.Version != 1 {
		t.Errorf("version %d, people %v", got.Version, got.People)
	}
}

func TestTodoSeries(t *testing.T) {
	a, w := moduleApp(t)
	path := created(t, a, "adam", "title", "Vynést koš", "date", "2026-12-31", "time", "08:00", "space", "family",
		"freq", "weekly", "weekdays", "th", "interval", "")
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", famtest.Args{"id": strings.TrimPrefix(path, "/todos/")})
	to := a.get("adam", "/todos/series/"+got.SeriesID)
	a.status(to, http.StatusSeeOther)
	if to.Header().Get("Location") != path {
		t.Errorf("series leads to %q", to.Header().Get("Location"))
	}
	a.status(a.get("cizi", "/todos/series/"+got.SeriesID), http.StatusNotFound)
	has(t, a.status(a.get("adam", path), http.StatusOK), "Tentokrát přeskočit", "Tento a další", "Opakování")
	has(t, a.status(a.get("adam", "/todos/edit/"+got.ID), http.StatusOK), "Celou sérii")
	a.status(a.post("adam", path+"/skip"), http.StatusSeeOther)
	a.status(a.post("adam", path+"/reopen"), http.StatusSeeOther)
	a.status(a.post("adam", path+"/snooze", "minutes", "60"), http.StatusSeeOther)
	a.status(a.post("adam", path+"/cancel", "sure", "1", "scope", "all", "version",
		strconv.Itoa(famtest.Do[todo.Saved](w, "adam", "todo_get", famtest.Args{"id": got.ID}).Version)), http.StatusSeeOther)
}

func TestTodoBlockTimeLink(t *testing.T) {
	a, w := moduleApp(t)
	path := created(t, a, "adam", "key", "b1", "title", "Daňové papíry", "space", "family")
	taskID := strings.TrimPrefix(path, "/todos/")
	block := `href="/events/new?todo=` + taskID + `"`
	has(t, a.status(a.get("adam", path), http.StatusOK), block, "Zablokovat čas v kalendáři", "<dt>Autor</dt>")

	// The form offers the term of the task. The name is only a hint:
	// sent as typed, it would pass the check for a private task in a shared calendar.
	due := created(t, a, "adam", "key", "b0", "title", "Vyzvednout balík", "date", "2026-12-31", "time", "17:30")
	form := a.status(a.get("adam", "/events/new?todo="+strings.TrimPrefix(due, "/todos/")), http.StatusOK)
	has(t, form, `name="date" value="2026-12-31"`, `name="time" value="17:30"`, `placeholder="Vyzvednout balík"`)
	a.status(a.get("bara", "/events/new?todo="+strings.TrimPrefix(due, "/todos/")), http.StatusNotFound)

	made := a.post("adam", "/events", "todo_id", taskID, "target", "space:family", "date", "2026-12-31", "time", "09:00", "key", "e1")
	a.status(made, http.StatusSeeOther)
	event, _, _ := strings.Cut(made.Header().Get("Location"), "?")
	page := a.status(a.get("adam", path), http.StatusOK)
	has(t, page, `href="`+event+`">Zablokovaný čas v kalendáři`)
	lacks(t, page, block)

	other := created(t, a, "adam", "key", "b2", "title", "Hotová věc", "space", "family")
	a.status(a.post("adam", other+"/complete"), http.StatusSeeOther)
	lacks(t, a.status(a.get("adam", other), http.StatusOK), "/events/new?todo=")

	w.Must(w.Runner.SetModule(t.Context(), w.IDs["adam"], domain.ModCalendar, false))
	lacks(t, a.status(a.get("adam", path), http.StatusOK), "/events/new?todo=", "Zablokovaný čas v kalendáři")
}
