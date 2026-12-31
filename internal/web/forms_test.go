package web

import (
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/famtest"
)

// Forms of the family modules that need no request key: sending one twice
// writes nothing the first time did not. "page action" as in the template.
var keyless = map[string]string{
	"assets_card /files/{{.ID}}/delete":          "a deleted file cannot be deleted again",
	"assets_log /files/{{.ID}}/delete":           "as above",
	"docs_one /files/{{.ID}}/delete":             "as above",
	"docs_warranty /files/{{.ID}}/delete":        "as above",
	"inventory_item /files/{{.ID}}/delete":       "as above",
	"todo_detail /files/{{.ID}}/delete":          "as above",
	"album_moment /files/{{.ID}}/delete":         "as above",
	"docs_one /docs/{{.ID}}/number":              "shows a number; the audit records every look",
	"album_moment /album/moments/{{.M.ID}}/add":  "a thing is in an album once",
	"album_one /album/albums/{{.A.ID}}/add":      "as above",
	"album_one /album/albums/{{$v.A.ID}}/remove": "taking out what is out changes nothing",

	"digest_settings /digest/settings":                 "own settings, the same twice is the same",
	"notices_settings /notices/settings":               "as above",
	"notices_settings /notices/late":                   "as above",
	"notices_settings /notices/devices/{{.ID}}/verify": "a code is spent by its first use",
	"notices_settings /notices/devices/{{.ID}}/remove": "a removed phone stays removed",

	"panel_settings {{$a.Path}}/publish":                    "sets what is published",
	"panel_settings /settings/panel/gate":                   "sets a choice",
	"panel_settings {{$a.Path}}/connections/{{.ID}}/revoke": "a revoked token stays revoked",
	"panel_settings /settings/panel/accounts":               "the name of an account is taken once",
	"panel_settings {{$a.Path}}/token":                      "known gap: a token is shown once and no operation keeps its key",

	// Not operations of the catalog, so there is no key they could keep.
	"calendar_account /calendar/connections/{{.Account.ID}}/google":   "starts a sign-in elsewhere",
	"calendar_account /calendar/connections/{{.Account.ID}}/choose":   "a calendar is read once per account",
	"calendar_account /calendar/connections/{{.Account.ID}}/password": "sets a value",
	"calendar_account /calendar/connections/{{.Account.ID}}/remove":   "a removed account stays removed",
	"calendar_connections /calendar/bindings/{{.ID}}/sync":            "synchronization is repeatable",
	"calendar_connections /calendar/bindings/{{.ID}}/write":           "sets a value",
	"calendar_connections /calendar/bindings/{{.ID}}/remove":          "a removed binding stays removed",
	"calendar_google /calendar/google":                                "the code of Google works once",
	"calendar_conflicts /calendar/conflicts/{{.ID}}":                  "bound to the versions seen",
}

var (
	postForms = regexp.MustCompile(`(?s)<form\b[^>]*method="post"[^>]*>.*?</form>`)
	formTo    = regexp.MustCompile(`action="(.*?)"[ >]`)
	// A key, or the version the person saw: a second sending is refused by it.
	guarded = regexp.MustCompile(`\{\{requestKey\}\}|name="(request_id|key|version|round)"`)
)

// A new form that creates or adds something cannot be left without a key.
func TestEveryModuleFormCarriesARequestKey(t *testing.T) {
	pages := []string{"today", "partials", "panel_settings"}
	for _, m := range webModules {
		pages = append(pages, m.Pages...)
	}
	used := map[string]bool{}
	for _, page := range pages {
		raw, err := templateFS.ReadFile("templates/" + page + ".html")
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range postForms.FindAllString(string(raw), -1) {
			to := formTo.FindStringSubmatch(form)
			if to == nil {
				t.Fatalf("%s: a form without action: %s", page, form)
			}
			name := page + " " + to[1]
			// The search of the header and the accounts of MCP are not
			// family modules.
			if page == "partials" && to[1] != "/todos" || guarded.MatchString(form) {
				continue
			}
			used[name] = true
			if keyless[name] == "" {
				t.Errorf("%s: the form carries neither a request key nor a version", name)
			}
		}
	}
	var names []string
	for name := range keyless {
		if !used[name] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if len(names) > 0 {
		t.Errorf("exceptions without a form: %v", names)
	}
}

func written(w *famtest.World) (n int) {
	w.Must(w.Pool.QueryRow(w.T.Context(), `SELECT (SELECT count(*) FROM objects)+(SELECT count(*) FROM object_events)
		+(SELECT count(*) FROM files)+(SELECT count(*) FROM notify_devices)`).Scan(&n))
	return n
}

// twice sends one form two times, as a slow connection does: both are
// answered alike and the second writes nothing.
func twice(t *testing.T, a *app, w *famtest.World, user, path string, kv ...string) string {
	t.Helper()
	// The quick form of a task and the lists call the same key "key".
	key := "twice " + path + strings.Join(kv, " ")
	kv = append(kv, "request_id", key, "key", key)
	first := a.post(user, path, kv...)
	a.status(first, http.StatusSeeOther)
	n := written(w)
	second := a.post(user, path, kv...)
	a.status(second, http.StatusSeeOther)
	if got := written(w); got != n {
		t.Errorf("%s sent again wrote %d more", path, got-n)
	}
	return strings.Split(first.Header().Get("Location"), "?")[0]
}

func TestFormSentTwiceWritesOnce(t *testing.T) {
	a, w := moduleApp(t)
	war := twice(t, a, w, "adam", "/warranties", "name", "Pračka", "purchased_on", "2026-12-01", "months", "24", "space", "family")
	twice(t, a, w, "adam", war+"/claims", "problem", "Neodčerpá")
	var claim string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT id::text FROM warranty_claims`).Scan(&claim))
	twice(t, a, w, "adam", war+"/claim-steps", "claim_id", claim, "state", "accepted", "note", "Uznáno")
	twice(t, a, w, "adam", war+"/task", "due", "")
	twice(t, a, w, "adam", war+"/replace", "keep_end", "1")
	doc := twice(t, a, w, "adam", "/docs", "type", "id", "title", "Vymyšlený průkaz", "valid_to", "2027-01-20")
	twice(t, a, w, "adam", doc+"/replace", "title", "Nový průkaz", "valid_to", "2030-01-01")

	twice(t, a, w, "adam", "/calendar/calendars/", "name", "Kroužky", "space", "family")
	twice(t, a, w, "adam", "/energy/appliances", "name", "Pračka", "profile", "90x2", "phase", "")

	thing := twice(t, a, w, "adam", "/inventory", "name", "Klíče", "type", "thing", "space", "family")
	box := twice(t, a, w, "adam", "/inventory", "name", "Box", "type", "box", "space", "family")
	twice(t, a, w, "adam", thing+"/move", "to", strings.TrimPrefix(box, "/inventory/"))
	twice(t, a, w, "adam", thing+"/lend", "to", "Soused")
	twice(t, a, w, "adam", thing+"/return")

	twice(t, a, w, "adam", "/meals/restrictions", "who", "Eva", "avoid", "lepek", "space", "family")
	twice(t, a, w, "adam", "/meals/stock", "name", "mouka", "quantity", "1", "unit", "kg", "space", "family")

	todo := twice(t, a, w, "adam", "/todos", "title", "Vynést koš", "date", "2026-12-31", "time", "18:00", "space", "family")
	twice(t, a, w, "adam", todo+"/snooze", "minutes", "60")

	twice(t, a, w, "adam", "/kids/chores", "title", "Zuby", "icon", "teeth", "child", "dite", "points", "5", "due", "2026-12-30")
	var task string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT t.object_id::text FROM todos t JOIN object_links l ON l.from_id=t.object_id
		JOIN kids_chores k ON k.object_id=l.to_id`).Scan(&task))
	twice(t, a, w, "dite", "/kids/tasks/"+task+"/done")
	twice(t, a, w, "dite", "/kids/tasks/"+task+"/undo")

	twice(t, a, w, "adam", "/pets", "name", "Rex", "species", "pes")
	var animal string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT object_id::text FROM pets`).Scan(&animal))
	pet := "/pets/" + animal
	twice(t, a, w, "adam", pet+"/log", "type", "feeding", "part", "evening")
	var fed string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT object_id::text FROM pet_logs`).Scan(&fed))
	twice(t, a, w, "adam", "/pets/records/"+fed+"/remove", "pet", animal)
	twice(t, a, w, "adam", pet+"/terms", "label", "vzteklina", "date", "2027-01-10", "remind_days", "7")
	twice(t, a, w, "adam", pet+"/terms", "label", "vzteklina", "remove", "1")

	account := func(key string) {
		a.status(a.post("adam", "/calendar/connections", "provider", "ics", "url", "https://kroužky.example/c.ics", "request_id", key,
			"password", ownerPass), http.StatusSeeOther)
	}
	account("one")
	account("one")
	account("two")
	var accounts int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM cal_accounts`).Scan(&accounts))
	if accounts != 2 {
		t.Errorf("two forms, one sent twice: %d accounts", accounts)
	}
}

// The buttons of the first page post straight to the module.
func TestTodayButtonsCarryARequestKey(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/pets", "name", "Rex", "species", "pes"), http.StatusSeeOther)
	var pet string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT object_id::text FROM pets`).Scan(&pet))
	a.status(a.post("adam", "/pets/"+pet+"/plans", "type", "feeding", "part", "evening", "time", "20:00", "freq", "daily"), http.StatusSeeOther)
	body := a.status(a.get("adam", "/today"), http.StatusOK)
	for _, form := range postForms.FindAllString(body, -1) {
		if strings.Contains(form, "/log") && strings.Contains(form, `name="request_id"`) {
			return
		}
	}
	t.Error("no key in the card")
}
