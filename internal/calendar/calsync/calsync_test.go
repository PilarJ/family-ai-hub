package calsync

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/netguard"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), calendar.Ops())
)

type hub struct {
	*famtest.World
	s       Service
	binding string
	cal     string
}

// connect adds an account and chooses its first calendar for the family.
func connect(t *testing.T, in NewAccount) hub {
	t.Helper()
	w := famtest.New(t, catalog)
	h := hub{World: w, s: Service{Runner: w.Runner}}
	account, err := h.s.Connect(ctx, w.IDs["adam"], in)
	w.Must(err)
	if in.Provider == Google {
		w.Must(h.s.SignIn(ctx, w.IDs["adam"], account, "kod", "http://hub/back"))
	}
	_, remotes, err := h.s.Remotes(ctx, w.IDs["adam"], account)
	w.Must(err)
	w.Must(h.s.Choose(ctx, w.IDs["adam"], account, remotes[0], "family", 30, 400))
	_, bindings, err := h.s.Status(ctx, w.IDs["adam"])
	w.Must(err)
	h.binding, h.cal = bindings[0].ID, bindings[0].CalendarID
	return h
}

// Choose starts reading one remote calendar.
func (s Service) Choose(ctx context.Context, id *domain.Identity, account string, remote Remote, space string, past, future int) error {
	return s.ChooseAll(ctx, id, account, []Choice{{Remote: remote, Space: space}}, past, future)
}

func (h hub) sync() {
	h.T.Helper()
	if err := h.s.Sync(ctx, h.binding); err != nil {
		h.T.Fatalf("sync: %v", err)
	}
}

func (h hub) status() Binding {
	h.T.Helper()
	_, b, err := h.s.Status(ctx, h.IDs["adam"])
	h.Must(err)
	return b[0]
}

func (h hub) events(from string, days int) []string {
	h.T.Helper()
	out := []string{}
	for _, e := range famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": from, "days": days, "calendar": h.cal}).Items {
		out = append(out, e.Start+" "+e.Title)
	}
	return out
}

func (h hub) find(title string) calendar.Event {
	h.T.Helper()
	items := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-01", "days": 366, "query": title}).Items
	if len(items) == 0 {
		h.T.Fatalf("no event %q", title)
	}
	return items[0]
}

func (h hub) rename(title, to string) {
	h.T.Helper()
	ev := h.find(title)
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": to, "scope": "all"})
}

func vcal(events ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//x\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n"
}

func block(lines ...string) string {
	return "BEGIN:VEVENT\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

// A weekly lesson over the spring clock change with one moved and one
// cancelled occurrence, and a school holiday.
func sample() (lesson, holiday string) {
	lesson = vcal(block("UID:lesson@x", "DTSTART;TZID=Europe/Prague:20270322T170000", "DTEND;TZID=Europe/Prague:20270322T180000",
		"SUMMARY:Lekce", "RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE;TZID=Europe/Prague:20270405T170000", "X-CUSTOM:nech me",
		"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM"),
		block("UID:lesson@x", "RECURRENCE-ID;TZID=Europe/Prague:20270329T170000", "DTSTART;TZID=Europe/Prague:20270330T180000",
			"DTEND;TZID=Europe/Prague:20270330T190000", "SUMMARY:Lekce přesunutá"))
	holiday = vcal(block("UID:holiday@x", "DTSTART;VALUE=DATE:20270705", "DTEND;VALUE=DATE:20270707", "SUMMARY:Prázdniny"))
	return
}

var lessons = []string{"2027-03-22T17:00 Lekce", "2027-03-30T18:00 Lekce přesunutá", "2027-04-12T17:00 Lekce"}

func TestCalDAV(t *testing.T) {
	dav := newDAV()
	lesson, holiday := sample()
	dav.put("lekce.ics", lesson)
	dav.put("prazdniny.ics", holiday)
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	h.sync()
	if got := h.events("2027-03-20", 30); !slices.Equal(got, lessons) {
		t.Fatalf("read: %v", got)
	}
	if got := h.events("2027-07-05", 1); !slices.Equal(got, []string{"2027-07-05 Prázdniny"}) || len(h.events("2027-07-07", 1)) != 0 {
		t.Errorf("holiday: %v", got)
	}
	// Reading only: nothing can be changed here.
	ev := h.find("Lekce")
	h.Refused("adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": "x", "scope": "all"}, domain.ErrForbidden)
	h.sync()
	if dav.puts != 0 {
		t.Fatal("wrote without permission")
	}

	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	if dav.puts != 0 {
		t.Fatalf("rewrote unchanged events: %d", dav.puts)
	}
	h.rename("Lekce", "Klavír")
	h.sync()
	text := dav.get("lekce.ics")
	for _, want := range []string{"SUMMARY:Klavír", "X-CUSTOM:nech me", "BEGIN:VALARM", "RRULE:FREQ=WEEKLY;COUNT=4", "RECURRENCE-ID;TZID=Europe/Prague:20270329T170000", "EXDATE"} {
		if !strings.Contains(text, want) {
			t.Errorf("written back without %s:\n%s", want, text)
		}
	}
	// What we wrote coming back is not a change, also without an ETag answer.
	h.sync()
	h.sync()
	if dav.puts != 1 || h.status().Conflicts != 0 {
		t.Errorf("loop: %d writes", dav.puts)
	}
	// A new event of the Hub goes out, and its cancellation too.
	dav.noETag = true
	made := famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Zubař", "start": "2027-01-05T09:00", "calendar": h.cal})
	h.sync()
	h.sync()
	if dav.puts != 2 || len(dav.all()) != 3 {
		t.Fatalf("new: %d writes, %d items", dav.puts, len(dav.all()))
	}
	famtest.Do[calendar.Saved](h.World, "adam", "event_cancel", famtest.Args{"id": made.ID})
	h.sync()
	if len(dav.all()) != 2 {
		t.Errorf("not deleted there: %d", len(dav.all()))
	}
	// An expired position leads to a full listing, without duplicates.
	dav.expired = 1000
	h.sync()
	if got := h.events("2027-03-20", 30); len(got) != 3 {
		t.Errorf("after expiry: %v", got)
	}
	dav.expired = 0
	// Deleted there is deleted here.
	dav.remove("prazdniny.ics")
	h.sync()
	if got := h.events("2027-07-05", 1); len(got) != 0 {
		t.Errorf("still here: %v", got)
	}
}

func TestLostAccessDeletesNothing(t *testing.T) {
	dav := newDAV()
	lesson, holiday := sample()
	dav.put("lekce.ics", lesson)
	dav.put("prazdniny.ics", holiday)
	server := httptest.NewServer(dav)
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	h.sync()
	for status, want := range map[int]error{401: ErrAuth, 403: ErrAuth, 404: ErrGone, 500: ErrRemote} {
		dav.status = status
		h.Advance(fullAge + 1)
		if err := h.s.Sync(ctx, h.binding); !errors.Is(err, want) {
			t.Fatalf("%d: %v", status, err)
		}
		if b := h.status(); b.LastError == "" {
			t.Errorf("%d: status %q", status, b.LastError)
		}
	}
	dav.status = 0
	// A full listing that is suddenly empty is not believed.
	kept := dav.items
	dav.items = map[string]*object{}
	h.Advance(fullAge + 1)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrEmpty) {
		t.Fatal("empty listing: ", err)
	}
	server.Close()
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, netguard.ErrDial) {
		t.Fatal("outage: ", err)
	}
	_ = kept
	h.SetClock("2027-03-01 10:00")
	if got := h.events("2027-03-20", 30); !slices.Equal(got, lessons) {
		t.Errorf("events after failures: %v", got)
	}
}

func TestConflictKeepsBothVersions(t *testing.T) {
	dav := newDAV()
	for _, name := range []string{"a", "b"} {
		dav.put(name+".ics", vcal(block("UID:"+name+"@x", "DTSTART:20270110T090000Z", "DTEND:20270110T100000Z", "SUMMARY:Akce "+name)))
	}
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	for _, name := range []string{"a", "b"} {
		h.rename("Akce "+name, "Hub "+name)
		dav.put(name+".ics", vcal(block("UID:"+name+"@x", "DTSTART:20270110T090000Z", "DTEND:20270110T100000Z", "SUMMARY:Jinde "+name)))
	}
	h.sync()
	h.sync()
	conflicts, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	if len(conflicts) != 2 || dav.puts != 0 {
		t.Fatalf("conflicts %d, writes %d", len(conflicts), dav.puts)
	}
	if list, err := h.s.Conflicts(ctx, h.IDs["bara"]); err != nil || len(list) != 0 {
		t.Error("another parent and the conflicts: ", list, err)
	}
	for _, c := range conflicts {
		h.Must(h.s.Resolve(ctx, h.IDs["adam"], c.ID, c.Hub.Title == "Hub a", c.Seen))
	}
	h.sync()
	h.sync()
	if got := h.events("2027-01-10", 1); !slices.Equal(got, []string{"2027-01-10T09:00 Hub a", "2027-01-10T09:00 Jinde b"}) {
		t.Errorf("hub: %v", got)
	}
	if !strings.Contains(dav.get("a.ics"), "Hub a") || !strings.Contains(dav.get("b.ics"), "Jinde b") || dav.puts != 1 {
		t.Errorf("there (%d writes): %v", dav.puts, dav.all())
	}
}

// A write that reached the server while the Hub did not record it is found
// again and not repeated.
func TestRestartInTheMiddle(t *testing.T) {
	dav := newDAV()
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Zubař", "start": "2027-01-05T09:00", "calendar": h.cal})
	h.sync()
	_, err := h.Pool.Exec(ctx, `DELETE FROM cal_links`)
	h.Must(err)
	_, err = h.Pool.Exec(ctx, `UPDATE cal_bindings SET cursor=''`)
	h.Must(err)
	h.sync()
	h.sync()
	if len(dav.all()) != 1 || len(h.events("2027-01-05", 1)) != 1 || h.status().Conflicts != 0 {
		t.Errorf("there %d, here %v", len(dav.all()), h.events("2027-01-05", 1))
	}
	// A lease held by another instance is respected; an abandoned one expires.
	_, err = h.Pool.Exec(ctx, `UPDATE cal_bindings SET lease_until=$1`, famtest.Local(t, "2026-12-30 19:05"))
	h.Must(err)
	dav.put("new.ics", vcal(block("UID:n@x", "DTSTART:20270106T090000Z", "SUMMARY:Nová")))
	h.sync()
	if len(h.events("2027-01-06", 1)) != 0 {
		t.Error("ran over a lease")
	}
	h.SetClock("2026-12-30 19:30")
	h.sync()
	if len(h.events("2027-01-06", 1)) != 1 {
		t.Error("abandoned lease not taken over")
	}
}

func TestRevokedAccessStopsSync(t *testing.T) {
	dav := newDAV()
	lesson, _ := sample()
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	dav.put("lekce.ics", lesson)
	_, err := h.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`, h.Spaces["family"], h.IDs["adam"].Principal.ID)
	h.Must(err)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, errRevoked) {
		t.Fatal("synced without access: ", err)
	}
	var events int
	h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM events`).Scan(&events))
	if events != 0 {
		t.Error("events written without access")
	}
}

func TestOnlyAdultsConnect(t *testing.T) {
	w := famtest.New(t, catalog)
	s := Service{Runner: w.Runner}
	for _, who := range []string{"dite", "panel", "hlas"} {
		if _, err := s.Connect(ctx, w.IDs[who], NewAccount{Provider: ICS, URL: "https://example.org/x.ics"}); domain.AsError(err).Code != domain.ErrForbidden.Code {
			t.Errorf("%s connecting: %v", who, err)
		}
	}
	for _, in := range []NewAccount{{Provider: ICS, URL: "http://example.org/x.ics"}, {Provider: CalDAV, URL: "https://example.org"}, {Provider: "x"}} {
		if _, err := s.Connect(ctx, w.IDs["adam"], in); domain.AsError(err).Code != domain.ErrInvalid.Code {
			t.Errorf("%+v: %v", in, err)
		}
	}
	// Without the home-network mark a private address is never reached.
	server := httptest.NewTLSServer(newDAV())
	defer server.Close()
	account, err := s.Connect(ctx, w.IDs["adam"], NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo"})
	w.Must(err)
	if _, _, err := s.Remotes(ctx, w.IDs["adam"], account); domain.AsError(err).Code != domain.ErrUnavailable.Code {
		t.Error("a private address: ", err)
	}
	// The password is nowhere in the database or the history in clear.
	var found bool
	w.Must(w.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cal_accounts WHERE position('heslo'::bytea in secret)>0)
		OR EXISTS(SELECT 1 FROM audit a WHERE a::text LIKE '%heslo%')`).Scan(&found))
	if found {
		t.Error("password readable")
	}
}

func TestICSSubscription(t *testing.T) {
	feed := &fakeFeed{}
	lesson, _ := sample()
	feed.set(lesson, 0)
	server := httptest.NewServer(feed)
	defer server.Close()
	h := connect(t, NewAccount{Provider: ICS, URL: server.URL + "/tajna-adresa.ics", AllowPrivate: true})
	h.sync()
	h.sync()
	if got := h.events("2027-03-20", 30); !slices.Equal(got, lessons) {
		t.Fatalf("read: %v", got)
	}
	if err := h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true); domain.AsError(err).Code != domain.ErrInvalid.Code {
		t.Error("write on a feed: ", err)
	}
	feed.set("<html>chyba</html>", 0)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrAnswer) {
		t.Error("garbage accepted: ", err)
	}
	feed.set("", 404)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrGone) {
		t.Error("404 accepted: ", err)
	}
	feed.set(vcal(), 0)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrEmpty) {
		t.Error("empty feed accepted: ", err)
	}
	if got := h.events("2027-03-20", 30); len(got) != 3 {
		t.Errorf("lost: %v", got)
	}
	// A second account with the same identity brings no second copy.
	other, err := h.s.Connect(ctx, h.IDs["adam"], NewAccount{Provider: ICS, URL: server.URL + "/jina.ics", AllowPrivate: true})
	h.Must(err)
	feed.set(lesson, 0)
	h.Must(h.s.Choose(ctx, h.IDs["adam"], other, Remote{Ref: "feed", Name: "Kopie"}, "family", 30, 400))
	h.Must(h.s.Tick(ctx))
	all := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-03-22", "days": 1}).Items
	if len(all) != 1 {
		t.Errorf("imported twice: %d", len(all))
	}
}

func TestGoogle(t *testing.T) {
	g := newGoogle()
	server := httptest.NewServer(g)
	defer server.Close()
	api, token := GoogleAPI, GoogleToken
	GoogleAPI, GoogleToken = server.URL, server.URL+"/token"
	defer func() { GoogleAPI, GoogleToken = api, token }()
	at := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "lekce", Summary: "Lekce", Start: at("2027-03-22T17:00:00+01:00"), End: at("2027-03-22T18:00:00+01:00"),
		Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE;TZID=Europe/Prague:20270405T170000"}})
	g.set(gEvent{ID: "lekce_20270329T150000Z", SeriesID: "lekce", Original: at("2027-03-29T17:00:00+02:00"), Summary: "Lekce přesunutá",
		Start: at("2027-03-30T18:00:00+02:00"), End: at("2027-03-30T19:00:00+02:00")})
	h := connect(t, NewAccount{Provider: Google, ClientID: "id", ClientSecret: "tajemstvi"})
	h.sync()
	if got := h.events("2027-03-20", 30); !slices.Equal(got, lessons) {
		t.Fatalf("read: %v", got)
	}
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	h.sync()
	if g.events["lekce"].Summary != "Klavír" || g.events["lekce"].Recurrence == nil {
		t.Errorf("written: %+v", g.events["lekce"])
	}
	before := g.rev
	h.sync()
	h.sync()
	if g.rev != before || h.status().Conflicts != 0 {
		t.Errorf("loop: %d writes", g.rev-before)
	}
	famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Zubař", "start": "2027-01-05T09:00", "calendar": h.cal})
	h.sync()
	h.sync()
	if n := len(h.events("2027-01-05", 1)); n != 1 {
		t.Errorf("own event %d times", n)
	}
	// The answer to our write was lost: it is found again, not copied.
	_, err := h.Pool.Exec(ctx, `DELETE FROM cal_links WHERE object_id=(SELECT object_id FROM events WHERE uid LIKE '%@familyhub')`)
	h.Must(err)
	_, err = h.Pool.Exec(ctx, `UPDATE cal_bindings SET cursor=''`)
	h.Must(err)
	before = len(g.events)
	h.sync()
	h.sync()
	if len(g.events) != before || len(h.events("2027-01-05", 1)) != 1 {
		t.Errorf("after a lost answer: %d there, %v here", len(g.events), h.events("2027-01-05", 1))
	}
	// 410: the position expired, everything is listed again without copies.
	g.gone = g.rev + 1
	h.sync()
	if got := h.events("2027-03-20", 30); len(got) != 3 {
		t.Errorf("after 410: %v", got)
	}
	g.gone = 0
	// Changed on both sides between two readings: 412 or a conflict, never a loss.
	h.rename("Zubař", "Zubař Hub")
	for id, e := range g.events {
		if e.Summary == "Zubař" {
			c := *e
			c.Summary = "Zubař Google"
			g.set(c)
			_ = id
		}
	}
	h.sync()
	if h.status().Conflicts != 1 {
		t.Errorf("no conflict")
	}
	// Cancelled there.
	c := *g.events["lekce"]
	c.Status = "cancelled"
	g.set(c)
	h.sync()
	if got := h.events("2027-03-20", 30); len(got) != 0 {
		t.Errorf("cancelled series still here: %v", got)
	}
}

// Two instances of the job do not run a binding twice.
func TestConcurrentSync(t *testing.T) {
	dav := newDAV()
	lesson, holiday := sample()
	dav.put("lekce.ics", lesson)
	dav.put("prazdniny.ics", holiday)
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = h.s.Tick(ctx)
		}()
	}
	wg.Wait()
	var events, links int
	h.Must(h.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM events), (SELECT count(*) FROM cal_links)`).Scan(&events, &links))
	if events != 3 || links != 2 {
		t.Errorf("%d events, %d links", events, links)
	}
}

// The provider is away, one lesson is moved meanwhile and the Hub starts anew.
// Everything a client saw keeps its identity and nothing is there twice.
func TestOutageRestartAndMovedOccurrence(t *testing.T) {
	dav := newDAV()
	lesson, holiday := sample()
	dav.put("lekce.ics", lesson)
	dav.put("prazdniny.ics", holiday)
	h, _ := davHub(t, dav)
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.sync()
	seen := func() (keys []string) {
		for _, e := range famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-03-20", "days": 120}).Items {
			keys = append(keys, e.ID+" "+e.Occurrence)
		}
		slices.Sort(keys)
		return keys
	}
	before := seen()

	dav.status = 503
	moved := h.find("Lekce přesunutá")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": moved.ID, "version": moved.Version, "start": "2027-03-31T18:00"})
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrRemote) {
		t.Fatal("the outage: ", err)
	}
	h.Runner = ops.NewRunner(&ops.Env{Pool: h.Pool, Location: famtest.Prague, FilesKey: h.Runner.Env.FilesKey,
		BaseURL: h.Runner.Env.BaseURL, Clock: h.Clock}, catalog)
	h.s = Service{Runner: h.Runner}
	h.SetClock("2026-12-31 19:00")
	dav.status = 0
	h.sync()
	h.sync()

	if after := seen(); len(before) != 4 || !slices.Equal(before, after) {
		t.Errorf("before %v\nafter  %v", before, after)
	}
	text := dav.get("lekce.ics")
	if strings.Count(text, "RECURRENCE-ID") != 1 || !strings.Contains(text, "20270331T180000") || strings.Contains(text, "20270330T180000") {
		t.Errorf("there:\n%s", text)
	}
	if dav.puts != 1 || len(dav.all()) != 2 || h.status().Conflicts != 0 {
		t.Errorf("%d writes, %d items, %d conflicts", dav.puts, len(dav.all()), h.status().Conflicts)
	}
	for _, day := range []string{"2027-07-05", "2027-07-06"} {
		if d := famtest.Do[agenda.Day](h.World, "adam", "agenda_get", famtest.Args{"date": day}); len(d.Events) != 1 {
			t.Errorf("%s: %+v", day, d.Events)
		}
	}
}

// A password changed at the service is changed here too; the calendar stays the
// one it was.
func TestNewPassword(t *testing.T) {
	dav := newDAV()
	lesson, _ := sample()
	dav.put("lekce.ics", lesson)
	h, _ := davHub(t, dav)
	h.sync()
	dav.secret = "nove-heslo"
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrAuth) {
		t.Fatal("the old password: ", err)
	}
	account := h.status().AccountID
	h.Must(h.s.SetPassword(ctx, h.IDs["adam"], account, "nove-heslo"))
	if err := h.s.SetPassword(ctx, h.IDs["bara"], account, "x"); domain.AsError(err).Code != domain.ErrNotFound.Code {
		t.Errorf("another adult: %v", err)
	}
	h.Must(h.s.Tick(ctx)) // at once, without the delay after a failure
	_, bindings, err := h.s.Status(ctx, h.IDs["adam"])
	h.Must(err)
	if len(bindings) != 1 || bindings[0].LastError != "" || bindings[0].CalendarID != h.cal {
		t.Errorf("%+v", bindings)
	}
	if got := h.events("2027-03-20", 30); !slices.Equal(got, lessons) {
		t.Errorf("events: %v", got)
	}
}
