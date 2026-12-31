package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

func init() {
	unconfirmed["/events"] = "content"
	unconfirmed["/events/{id}"] = "content"
	unconfirmed["/events/{id}/cancel"] = "content"
	unconfirmed["/calendar/calendars/{$}"] = "content"
	unconfirmed["/calendar/calendars/{id}"] = "content"
	confirmedInline["/calendar/connections"] = "TestCalendarConnectionPages"
	confirmedInline["/calendar/bindings/{id}/write"] = "TestCalendarConnectionPages"
	confirmedInline["/calendar/connections/{id}/choose"] = "TestChooseSeveralCalendars" // when any may be written to
	unconfirmed["/calendar/connections/{id}/google"] = "only leaves for Google"
	unconfirmed["/calendar/connections/{id}/password"] = "the same account of the same server; it was confirmed when added"
	unconfirmed["/calendar/connections/{id}/remove"] = "takes access away"
	unconfirmed["/calendar/google"] = "finishes the sign-in of an account that was confirmed when added"
	unconfirmed["/calendar/bindings/{id}/sync"] = "runs what runs by itself"
	unconfirmed["/calendar/bindings/{id}/remove"] = "takes access away"
	unconfirmed["/calendar/conflicts/{id}"] = "content"
}

func TestCalendarPages(t *testing.T) {
	a, _ := moduleApp(t)
	a.status(a.get("adam", "/events/new"), http.StatusOK)
	a.status(a.get("panel", "/events/new"), http.StatusForbidden)
	w := a.post("adam", "/events", "title", "Plavání", "target", "space:family", "date", "2026-12-31", "time", "17:00",
		"people", "dite", "repeat", "weekly", "remind", "60", "key", "k1")
	a.status(w, http.StatusSeeOther)
	path, _, _ := strings.Cut(w.Header().Get("Location"), "?")
	// The same form sent twice makes one event.
	a.status(a.post("adam", "/events", "title", "Plavání", "target", "space:family", "date", "2026-12-31", "time", "17:00",
		"people", "dite", "repeat", "weekly", "remind", "60", "key", "k1"), http.StatusSeeOther)
	body := a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK)
	if strings.Count(body, "Plavání") != 1 || !strings.Contains(body, "17:00–18:00") {
		t.Errorf("week: %s", body)
	}
	a.status(a.get("adam", "/calendar?view=month&from=2027-01-15"), http.StatusOK)
	a.status(a.get("cizi", path), http.StatusNotFound)
	occurrence := "2027-01-07T17:00"
	page := a.status(a.get("adam", path+"?occurrence="+url.QueryEscape(occurrence)), http.StatusOK)
	version := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(page)[1]
	// The whole series moves an hour; its first day stays.
	a.status(a.post("adam", path, "version", version, "occurrence", occurrence, "scope", "all", "title", "Plavání",
		"orig_date", "2027-01-07", "orig_time", "17:00", "date", "2027-01-07", "time", "18:00",
		"orig_end_date", "2027-01-07", "orig_end_time", "18:00", "end_date", "2027-01-07", "end_time", "19:00",
		"people", "dite", "orig_remind", "60", "remind", "60"), http.StatusSeeOther)
	body = a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK)
	if !strings.Contains(body, "18:00–19:00") {
		t.Errorf("moved: %s", body)
	}
	// A new time of the series says which cancelled day it could not keep.
	a.status(a.post("adam", path+"/cancel", "version", "2", "scope", "this", "occurrence", "2027-01-14T18:00", "sure", "1"), http.StatusSeeOther)
	page = a.status(a.get("adam", path+"?occurrence="+url.QueryEscape(occurrence[:11]+"18:00")), http.StatusOK)
	version = regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(page)[1]
	w = a.post("adam", path, "version", version, "scope", "all", "title", "Plavání",
		"orig_date", "2027-01-07", "orig_time", "18:00", "date", "2027-01-07", "time", "17:00",
		"orig_end_date", "2027-01-07", "orig_end_time", "19:00", "end_date", "2027-01-07", "end_time", "19:00",
		"people", "dite", "orig_remind", "60", "remind", "60")
	a.status(w, http.StatusSeeOther)
	if body = a.status(a.get("adam", w.Header().Get("Location")), http.StatusOK); !strings.Contains(body, "neplatí") || !strings.Contains(body, "14. 1. 2027 18:00") {
		t.Errorf("dropped exceptions: %s", body)
	}
	version = regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(body)[1]
	a.status(a.post("adam", path+"/cancel", "version", "2", "scope", "all"), http.StatusBadRequest)
	a.status(a.post("adam", path+"/cancel", "version", version, "scope", "all", "sure", "1"), http.StatusSeeOther)
	if body = a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK); strings.Contains(body, "Plavání") {
		t.Error("still there")
	}

	a.status(a.post("adam", "/calendar/calendars/", "name", "Sport", "space", "family"), http.StatusSeeOther)
	list := a.status(a.get("adam", "/calendar/calendars/"), http.StatusOK)
	cal := regexp.MustCompile(`href="(/calendar/calendars/[0-9a-f-]{36})">Sport`).FindStringSubmatch(list)[1]
	a.status(a.get("adam", cal), http.StatusOK)
	a.status(a.post("dite", cal, "version", "1", "name", "x"), http.StatusForbidden)
	a.status(a.post("adam", cal, "version", "1", "name", "Sporty"), http.StatusSeeOther)
}

func TestCalendarConnectionPages(t *testing.T) {
	a, w := moduleApp(t)
	feed := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		_, _ = rw.Write([]byte("BEGIN:VCALENDAR\r\nX-WR-CALNAME:Škola\r\nBEGIN:VEVENT\r\nUID:1\r\nDTSTART:20270104T080000Z\r\nSUMMARY:Třídní schůzka\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	}))
	defer feed.Close()
	count := func(table string) (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&n))
		return n
	}
	for _, path := range []string{"/calendar/connections", "/calendar/conflicts"} {
		a.status(a.get("dite", path), http.StatusForbidden)
		a.status(a.get("bara", path), http.StatusOK)
		a.status(a.get("adam", path), http.StatusOK)
	}
	secret := feed.URL + "/tajna-adresa"
	add := []string{"provider", "ics", "url", secret, "private", "1"}
	// Without the password nothing is added, and the secret is not echoed.
	asked := a.status(a.post("adam", "/calendar/connections", add...), http.StatusOK)
	if strings.Contains(asked, "tajna-adresa") || count("cal_accounts") != 0 {
		t.Fatal("added or echoed without a confirmation")
	}
	a.status(a.post("bara", "/calendar/connections", append(add, "password", ownerPass)...), http.StatusForbidden)
	made := a.post("adam", "/calendar/connections", append(add, "password", ownerPass)...)
	a.status(made, http.StatusSeeOther)
	account := made.Header().Get("Location")
	page := a.status(a.get("adam", account), http.StatusOK)
	if !strings.Contains(page, "Škola") || strings.Contains(page, "tajna-adresa") {
		t.Fatalf("account page: %s", page)
	}
	a.status(a.post("adam", account+"/choose", "pick", "feed", "space feed", "family", "mode feed", "read", "past", "30", "future", "365"), http.StatusSeeOther)
	status := a.status(a.get("adam", "/calendar/connections"), http.StatusOK)
	binding := regexp.MustCompile(`/calendar/bindings/([0-9a-f-]{36})/sync`).FindStringSubmatch(status)[1]
	a.status(a.post("adam", "/calendar/bindings/"+binding+"/sync"), http.StatusSeeOther)
	status = a.status(a.get("adam", "/calendar/connections"), http.StatusOK)
	if !strings.Contains(status, "přijato 1") || !strings.Contains(status, "simulátorům") {
		t.Errorf("status: %s", status)
	}
	if !strings.Contains(a.status(a.get("bara", "/calendar?from=2027-01-04"), http.StatusOK), "Třídní schůzka") {
		t.Error("not in the calendar")
	}
	a.status(a.post("adam", "/calendar/bindings/"+binding+"/write", "write", "1"), http.StatusOK) // asks first
	a.status(a.post("adam", "/calendar/bindings/"+binding+"/write", "write", "1", "password", ownerPass), http.StatusBadRequest)
	// A conflict shows both sides, and a decision applies only to what was shown.
	_, err := w.Pool.Exec(t.Context(), `INSERT INTO cal_conflicts(id,binding_id,href,object_id,remote,remote_etag,remote_raw,created_at)
		SELECT gen_random_uuid(), binding_id, href, object_id, $1::jsonb, '', '', now() FROM cal_links`,
		`{"uid":"1","master":{"title":"Jiná schůzka","date":"2027-01-04","time":"08:00","tz":"UTC"},
		"overrides":{"2027-01-11":{"title":"Náhradní","date":"2027-01-12","time":"09:00","tz":"UTC"}}}`)
	w.Must(err)
	conflicts := a.status(a.get("adam", "/calendar/conflicts"), http.StatusOK)
	if !strings.Contains(conflicts, "Jiná schůzka") || !strings.Contains(conflicts, "Náhradní") {
		t.Errorf("conflict: %s", conflicts)
	}
	form := regexp.MustCompile(`action="(/calendar/conflicts/[0-9a-f-]{36})"`).FindStringSubmatch(conflicts)[1]
	seen := regexp.MustCompile(`name="seen" value="([^"]+)"`).FindStringSubmatch(conflicts)[1]
	a.status(a.post("adam", form, "keep", "hub", "seen", "x"), http.StatusConflict)
	a.status(a.post("adam", form, "keep", "hub", "seen", seen), http.StatusSeeOther)
	for _, path := range []string{account + "/password", account + "/choose", account + "/google", account + "/remove",
		"/calendar/bindings/" + binding + "/sync", "/calendar/bindings/" + binding + "/remove", "/calendar/bindings/" + binding + "/write", form} {
		a.status(a.post("bara", path, "remote_password", "x", "pick", "feed", "sure", "1", "keep", "hub", "seen", seen), http.StatusNotFound)
		a.status(a.post("dite", path, "remote_password", "x"), http.StatusForbidden)
	}
	a.status(a.get("bara", account), http.StatusNotFound)
	a.status(a.post("adam", account+"/password", "remote_password", "x"), http.StatusBadRequest) // a feed has none
	a.status(a.post("adam", account+"/remove", "sure", "1"), http.StatusSeeOther)
	if count("cal_accounts") != 0 {
		t.Error("still there")
	}
}

// More events than can be read: the pages say so and still show the tasks.
func TestCalendarTellsItIsNotWhole(t *testing.T) {
	a, w := moduleApp(t)
	for i := range 9 {
		a.status(a.post("adam", "/events", "title", "Schůzka", "target", "space:family", "date", "2026-12-30", "time", "20:00",
			"key", "many"+strconv.Itoa(i)), http.StatusSeeOther)
	}
	created(t, a, "adam", "key", "task", "title", "Vynést koš", "date", "2026-12-30", "space", "family")
	const notWhole = "Výpis není úplný"
	lacks(t, a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK), notWhole)
	has(t, a.status(a.get("adam", "/today"), http.StatusOK), "Další dnešní události")

	_, err := w.Pool.Exec(t.Context(), `WITH one AS (SELECT e.*,o.kind,o.module,o.space_id,o.author_id,o.container_id,o.title
			FROM events e JOIN objects o ON o.id=e.object_id LIMIT 1),
		new AS (INSERT INTO objects(kind,module,space_id,author_id,container_id,title)
			SELECT kind,module,space_id,author_id,container_id,title FROM one, generate_series(1,3001) RETURNING id)
		INSERT INTO events SELECT (jsonb_populate_record(NULL::events, to_jsonb(e)||jsonb_build_object('object_id',new.id,'uid',new.id))).*
			FROM new, (SELECT * FROM events LIMIT 1) e`)
	w.Must(err)
	has(t, a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK), notWhole, "Vynést koš", "Schůzka")
	has(t, a.status(a.get("adam", "/today"), http.StatusOK), "Událostí je příliš mnoho", "Vynést koš")
}

// Blocking time for a task: the term left as filled in is taken over from the
// task on the server, one changed by hand is a choice of its own.
func TestBlockedTimeFormKeepsTheTaskPrivate(t *testing.T) {
	a, w := moduleApp(t)
	secret := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Dárek", "due": "2027-01-02T10:00"})
	form := a.status(a.get("adam", "/events/new?todo="+secret.ID), http.StatusOK)
	has(t, form, `value="2027-01-02"`, `value="10:00"`, `name="shown" value="2027-01-02T10:00:00&#43;01:00"`)
	block := func(task, target, date, clock, key string, more ...string) *httptest.ResponseRecorder {
		return a.post("adam", "/events", append([]string{"todo_id", task, "title", "Obsazeno", "target", target,
			"date", date, "time", clock, "key", key}, more...)...)
	}
	count := func() (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM events`).Scan(&n))
		return n
	}
	a.status(block(secret.ID, "space:family", "2027-01-02", "10:00", "s1", "shown", "2027-01-02T10:00"), http.StatusBadRequest)
	a.status(block(secret.ID, "space:family", "2027-01-02", "10:00", "s2"), http.StatusBadRequest) // no hidden field needed
	// The term of the task moved while the form was open: what it shows is not a choice.
	famtest.Do[todo.Saved](w, "adam", "todo_update", famtest.Args{"id": secret.ID, "version": secret.Version, "due": "2027-01-03T11:00"})
	a.status(block(secret.ID, "space:family", "2027-01-02", "10:00", "s3", "shown", "2027-01-02T10:00"), http.StatusConflict)
	if count() != 0 {
		t.Fatal("an event was made")
	}
	a.status(block(secret.ID, "space:family", "2027-01-03", "12:00", "s4", "shown", "2027-01-03T11:00"), http.StatusSeeOther)

	// A day without a time, and a quiet task.
	day := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Přání", "due": "2027-01-05"})
	a.status(block(day.ID, "space:family", "2027-01-05", "", "d1"), http.StatusBadRequest)
	a.status(block(day.ID, "space:private:adam", "2027-01-05", "", "d2"), http.StatusSeeOther)
	quiet := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Lékař", "due": "2027-01-06T08:00", "space": "family", "quiet": true})
	w1 := block(quiet.ID, "space:family", "2027-01-06", "08:00", "q1")
	a.status(w1, http.StatusSeeOther)
	path, _, _ := strings.Cut(w1.Header().Get("Location"), "?")
	if ev := famtest.Do[calendar.Saved](w, "adam", "event_get", famtest.Args{"id": strings.TrimPrefix(path, "/events/")}); !ev.Quiet {
		t.Error("the quiet of the task was lost")
	}

	// The second 02:30 of the autumn night stays the second one.
	night := famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Noc", "due": "2027-10-31T02:30:00+01:00"})
	w2 := block(night.ID, "space:private:adam", "2027-10-31", "02:30", "n1")
	a.status(w2, http.StatusSeeOther)
	path, _, _ = strings.Cut(w2.Header().Get("Location"), "?")
	ev := famtest.Do[calendar.Saved](w, "adam", "event_get", famtest.Args{"id": strings.TrimPrefix(path, "/events/")})
	if got := ev.StartAt.UTC().Format("15:04"); got != "01:30" {
		t.Errorf("start %s UTC", got)
	}
}

// Long events of many series make more rows than a page can hold.
func TestCalendarCapsTheRowsOfADay(t *testing.T) {
	a, w := moduleApp(t)
	a.status(a.post("adam", "/events", "title", "Schůzka", "target", "space:family", "date", "2026-12-28", "key", "one"), http.StatusSeeOther)
	created(t, a, "adam", "key", "task", "title", "Vynést koš", "date", "2026-12-30", "space", "family")
	_, err := w.Pool.Exec(t.Context(), `WITH one AS (SELECT e.*,o.kind,o.module,o.space_id,o.author_id,o.container_id,o.title
			FROM events e JOIN objects o ON o.id=e.object_id LIMIT 1),
		new AS (INSERT INTO objects(kind,module,space_id,author_id,container_id,title)
			SELECT kind,module,space_id,author_id,container_id,title FROM one, generate_series(1,60) RETURNING id)
		INSERT INTO events SELECT (jsonb_populate_record(NULL::events, to_jsonb(e)||jsonb_build_object('object_id',new.id,'uid',new.id))).*
			FROM new, (SELECT * FROM events LIMIT 1) e`)
	w.Must(err)
	body := a.status(a.get("adam", "/calendar?from=2026-12-28"), http.StatusOK)
	has(t, body, "Výpis není úplný", "Vynést koš")
	if n := strings.Count(body, ">Schůzka</a>"); n != maxDayEvents {
		t.Errorf("%d rows", n)
	}
}

// C1: the box of an occurrence is ticked because of its series; saving the form
// as it is does not make the mark the occurrence's own.
func TestEditingAnOccurrenceDoesNotKeepTheSeriesMark(t *testing.T) {
	a, w := moduleApp(t)
	s := famtest.Do[calendar.Saved](w, "adam", "event_create", famtest.Args{"title": "Terapie", "space": "family",
		"start": "2027-01-04T16:00", "repeat": famtest.Args{"freq": "weekly"}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", famtest.Args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "place": "Jinde"})
	series := func(quiet bool) {
		t.Helper()
		cur := famtest.Do[calendar.Saved](w, "adam", "event_get", famtest.Args{"id": s.ID})
		famtest.Do[calendar.Saved](w, "adam", "event_update", famtest.Args{"id": s.ID, "version": cur.Version, "scope": "all", "quiet": quiet})
	}
	series(true)
	page := a.status(a.get("adam", "/events/"+one.ID), http.StatusOK)
	has(t, page, `name="orig_quiet" value="1"`)
	version := regexp.MustCompile(`name="version" value="(\d+)"`).FindStringSubmatch(page)[1]
	a.status(a.post("adam", "/events/"+one.ID, "version", version, "title", "Terapie", "place", "Doma", "quiet", "1", "orig_quiet", "1"), http.StatusSeeOther)
	series(false)
	if got := famtest.Do[calendar.Saved](w, "adam", "event_get", famtest.Args{"id": one.ID}); got.Quiet || got.Place != "Doma" {
		t.Errorf("quiet %v, place %q", got.Quiet, got.Place)
	}
}

const davList = `<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">%s</d:multistatus>`

// calendarServer offers a calendar that can be written to and one that cannot.
func calendarServer(t *testing.T) string {
	one := func(name, right string) string {
		return `<d:response><d:href>/` + name + `/</d:href><d:propstat><d:prop><d:displayname>` + name + `</d:displayname>
			<d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:current-user-principal><d:href>/me/</d:href></d:current-user-principal>
			<c:calendar-home-set><d:href>/home/</d:href></c:calendar-home-set>
			<d:current-user-privilege-set><d:privilege><d:` + right + `/></d:privilege></d:current-user-privilege-set></d:prop>
			<d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`
	}
	s := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
		rw.WriteHeader(http.StatusMultiStatus)
		_, _ = fmt.Fprintf(rw, davList, one("Rodina", "write")+one("Svátky", "read"))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestChooseSeveralCalendars(t *testing.T) {
	a, w := moduleApp(t)
	has(t, a.status(a.get("adam", "/calendar"), http.StatusOK), "Připojit Google nebo Apple")
	made := a.post("adam", "/calendar/connections", "provider", "caldav", "url", calendarServer(t), "user", "u", "remote_password", "p",
		"private", "1", "password", ownerPass)
	a.status(made, http.StatusSeeOther)
	account := made.Header().Get("Location")
	page := a.status(a.get("adam", account), http.StatusOK)
	has(t, page, "Rodina", "Svátky", `value="write"`, "Do tohoto kalendáře tento účet zapisovat nesmí")
	refs := regexp.MustCompile(`name="pick" value="([^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(refs) != 2 {
		t.Fatalf("offered: %v", refs)
	}
	family, holidays := refs[0][1], refs[1][1]
	fields := []string{"pick", family, "pick", holidays, "space " + family, "family", "person " + family, "bara", "mode " + family, "write",
		"space " + holidays, "family", "mode " + holidays, "read", "past", "30", "future", "365"}
	count := func() (n int) {
		w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM cal_bindings`).Scan(&n))
		return n
	}
	// Writing asks for the password and keeps what was chosen.
	asked := a.status(a.post("adam", account+"/choose", fields...), http.StatusOK)
	if has(t, asked, holidays, "bara"); count() != 0 {
		t.Fatal("connected without the password")
	}
	a.status(a.post("adam", account+"/choose", append(fields, "password", ownerPass)...), http.StatusSeeOther)
	if count() != 2 {
		t.Fatalf("%d connected", count())
	}
	has(t, a.status(a.get("adam", account), http.StatusOK), "Připojený jako", "čtení i zápis")
	has(t, a.status(a.get("adam", "/calendar/connections"), http.StatusOK), "Bára")
	lacks(t, a.status(a.get("adam", "/calendar"), http.StatusOK), "Připojit Google nebo Apple")
	lacks(t, a.status(a.get("adam", "/events/new"), http.StatusOK), "space:family")
	// The form cannot ask for more than the account may.
	a.status(a.post("adam", account+"/choose", "pick", "/nic/", "past", "30", "future", "365"), http.StatusBadRequest)

	// Whose it is and the default are set on its page.
	list := a.status(a.get("adam", "/calendar/calendars/"), http.StatusOK)
	cal := regexp.MustCompile(`href="(/calendar/calendars/[0-9a-f-]{36})">Rodina`).FindStringSubmatch(list)[1]
	has(t, a.status(a.get("adam", cal), http.StatusOK), `name="orig_person" value="bara"`)
	a.status(a.post("adam", cal, "version", "1", "name", "Rodina", "person", "", "orig_person", "bara", "default", "1"), http.StatusSeeOther)
	page = a.status(a.get("adam", cal), http.StatusOK)
	lacks(t, page, "orig_person")
	has(t, page, "orig_default")
}
