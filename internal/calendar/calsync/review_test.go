package calsync

// Faults found by review: withdrawal during a write, concurrent changes, and
// listings that do not show everything.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5"
)

// hooked runs a function before the simulator sees a request. A true answer
// means the request was dealt with.
type hooked struct {
	next   http.Handler
	mu     sync.Mutex
	before func(w http.ResponseWriter, r *http.Request) bool
}

func (h *hooked) set(f func(w http.ResponseWriter, r *http.Request) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.before = f
}

func (h *hooked) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	f := h.before
	h.mu.Unlock()
	if f == nil || !f(w, r) {
		h.next.ServeHTTP(w, r)
	}
}

// hold stops the first request that matches until release is closed.
func hold(t *testing.T, match func(r *http.Request) bool) (f func(http.ResponseWriter, *http.Request) bool, entered chan struct{}, release func()) {
	entered, gate := make(chan struct{}), make(chan struct{})
	var once, opened sync.Once
	release = func() { opened.Do(func() { close(gate) }) }
	t.Cleanup(release) // a failed test must not leave the server waiting
	return func(_ http.ResponseWriter, r *http.Request) bool {
		if match(r) {
			once.Do(func() {
				close(entered)
				<-gate
			})
		}
		return false
	}, entered, release
}

func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("timeout: " + what)
	}
}

// blocked waits until n other sessions of this database wait for a lock.
func (h hub) blocked(n int) {
	h.T.Helper()
	for range 500 {
		var have int
		h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&have))
		if have >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.T.Fatalf("%d sessions never waited", n)
}

func davHub(t *testing.T, dav *fakeDAV) (hub, *hooked) {
	t.Helper()
	front := &hooked{next: dav}
	server := httptest.NewServer(front)
	t.Cleanup(server.Close)
	return connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true}), front
}

func googleHub(t *testing.T, g *fakeGoogle) (hub, *hooked) {
	t.Helper()
	front := &hooked{next: g}
	server := httptest.NewServer(front)
	api, token := GoogleAPI, GoogleToken
	GoogleAPI, GoogleToken = server.URL, server.URL+"/token"
	t.Cleanup(func() {
		GoogleAPI, GoogleToken = api, token
		server.Close()
	})
	return connect(t, NewAccount{Provider: Google, ClientID: "id", ClientSecret: "tajemstvi"}), front
}

func single2027(uid, title, day string) string {
	return vcal(block("UID:"+uid, "DTSTART:"+day+"T090000Z", "DTEND:"+day+"T100000Z", "SUMMARY:"+title))
}

// Taking the permission back waits for the one request under way and nothing
// further starts.
func TestWithdrawalDuringWrite(t *testing.T) {
	for name, withdraw := range map[string]func(h hub, account string) error{
		"write off": func(h hub, _ string) error { return h.s.SetWrite(ctx, h.IDs["adam"], h.binding, false) },
		"unbind":    func(h hub, _ string) error { return h.s.Unbind(ctx, h.IDs["adam"], h.binding) },
		"remove":    func(h hub, account string) error { return h.s.Remove(ctx, h.IDs["adam"], account) },
		// The id of a path may be written in capitals; the lock is the same one.
		"capitals": func(h hub, _ string) error {
			return h.s.SetWrite(ctx, h.IDs["adam"], strings.ToUpper(h.binding), false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dav := newDAV()
			dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
			dav.put("b.ics", single2027("b@x", "Akce b", "20270111"))
			h, front := davHub(t, dav)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			h.rename("Akce a", "Hub a")
			h.rename("Akce b", "Hub b")
			f, entered, release := hold(t, func(r *http.Request) bool { return r.Method == http.MethodPut })
			front.set(f)
			synced, withdrawn := make(chan struct{}), make(chan struct{})
			go func() { _ = h.s.Sync(ctx, h.binding); close(synced) }()
			wait(t, entered, "no write")
			account := h.status().AccountID
			var err error
			go func() { err = withdraw(h, account); close(withdrawn) }()
			h.waits(withdrawn) // for the write under way
			release()
			wait(t, withdrawn, "withdrawal")
			wait(t, synced, "sync")
			h.Must(err)
			if dav.puts != 1 {
				t.Errorf("%d writes", dav.puts)
			}
		})
	}
}

// Also between the requests of one Google event.
func TestWithdrawalBetweenRequestsOfOneEvent(t *testing.T) {
	g := newGoogle()
	seedLesson(g)
	h, front := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	moved := h.find("Lekce přesunutá")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": moved.ID, "version": moved.Version, "title": "Náhrada"})
	f, entered, release := hold(t, func(r *http.Request) bool { return r.Method == http.MethodPatch })
	front.set(f)
	synced, withdrawn := make(chan struct{}), make(chan struct{})
	go func() { _ = h.s.Sync(ctx, h.binding); close(synced) }()
	wait(t, entered, "no write")
	before := g.rev
	var err error
	go func() { err = h.s.SetWrite(ctx, h.IDs["adam"], h.binding, false); close(withdrawn) }()
	h.blocked(1)
	release()
	wait(t, withdrawn, "withdrawal")
	wait(t, synced, "sync")
	h.Must(err)
	if g.rev != before+1 {
		t.Errorf("%d writes", g.rev-before)
	}
}

func TestSyncNeedsModuleAndReadingRight(t *testing.T) {
	for name, sql := range map[string]string{
		"module off": `UPDATE settings SET value=value||'{"calendar":false}' WHERE key='modules'`,
		"no tool":    `UPDATE principals SET allowed_tools='{calendar_list}' WHERE name='adam'`,
	} {
		t.Run(name, func(t *testing.T) {
			dav := newDAV()
			dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
			h, _ := davHub(t, dav)
			_, err := h.Pool.Exec(ctx, sql)
			h.Must(err)
			_ = h.s.Sync(ctx, h.binding)
			var events int
			h.Must(h.Pool.QueryRow(ctx, `SELECT count(*) FROM events`).Scan(&events))
			if events != 0 {
				t.Error("synchronised")
			}
		})
	}
}

// conflictHub has one event changed on both sides.
func conflictHub(t *testing.T) (hub, *fakeDAV) {
	t.Helper()
	dav := newDAV()
	dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Akce a", "Hub a")
	dav.put("a.ics", single2027("a@x", "Jinde a", "20270110"))
	h.sync()
	if h.status().Conflicts != 1 {
		t.Fatal("no conflict")
	}
	return h, dav
}

func TestConflictsNeedAReadableCalendar(t *testing.T) {
	h, _ := conflictHub(t)
	list, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	_, err = h.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`, h.Spaces["family"], h.IDs["adam"].Principal.ID)
	h.Must(err)
	after, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	if len(after) != 0 {
		t.Errorf("shown without access: %+v", after)
	}
	if err := h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, false, list[0].Seen); domain.AsError(err).Code != domain.ErrNotFound.Code {
		t.Error("resolved without access: ", err)
	}
}

// Synchronisation holds the binding and then writes the conflict; a decision
// has to take them in the same order.
func TestResolveLockOrder(t *testing.T) {
	h, _ := conflictHub(t)
	list, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{})
	h.Must(err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	_, err = tx.Exec(ctx, `SELECT 1 FROM cal_bindings WHERE id=$1 FOR UPDATE`, h.binding)
	h.Must(err)
	done := make(chan error, 1)
	go func() { done <- h.s.Resolve(ctx, h.IDs["adam"], list[0].ID, true, list[0].Seen) }()
	h.blocked(1)
	_, err = tx.Exec(ctx, `UPDATE cal_conflicts SET remote_etag=remote_etag WHERE binding_id=$1`, h.binding)
	if err != nil {
		t.Fatal("synchronisation: ", err)
	}
	h.Must(tx.Commit(ctx))
	if err := <-done; err != nil {
		t.Error("decision: ", err)
	}
}

// A decision applies only to the two versions that were shown.
func TestResolveChecksWhatWasShown(t *testing.T) {
	h, dav := conflictHub(t)
	shown, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	dav.put("a.ics", single2027("a@x", "Ještě jinak", "20270110"))
	h.sync()
	err = h.s.Resolve(ctx, h.IDs["adam"], shown[0].ID, false, shown[0].Seen)
	if domain.AsError(err).Code != domain.ErrStateConflict.Code {
		t.Fatalf("stale decision: %v", err)
	}
	if h.status().Conflicts != 1 || len(h.events("2027-01-10", 1)) != 1 || !strings.Contains(h.events("2027-01-10", 1)[0], "Hub a") {
		t.Errorf("changed anyway: %v", h.events("2027-01-10", 1))
	}
	shown, err = h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	h.rename("Hub a", "Hub znovu")
	err = h.s.Resolve(ctx, h.IDs["adam"], shown[0].ID, true, shown[0].Seen)
	if domain.AsError(err).Code != domain.ErrStateConflict.Code {
		t.Fatalf("stale Hub side: %v", err)
	}
}

func TestConflictShowsOccurrences(t *testing.T) {
	dav := newDAV()
	lesson, _ := sample()
	dav.put("lekce.ics", lesson)
	h, _ := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	moved := h.find("Lekce přesunutá")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": moved.ID, "version": moved.Version, "start": "2027-03-31T18:00"})
	dav.put("lekce.ics", strings.Replace(strings.Replace(lesson, "20270330T180000", "20270401T180000", 1), "20270330T190000", "20270401T190000", 1))
	h.sync()
	list, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	if len(list) != 1 {
		t.Fatalf("conflicts: %d", len(list))
	}
	hubSide, other := strings.Join(list[0].Hub.Changes, "|"), strings.Join(list[0].Remote.Changes, "|")
	if !strings.Contains(hubSide, "2027-03-31") || !strings.Contains(other, "2027-04-01") {
		t.Errorf("hub %q, there %q", hubSide, other)
	}
}

// A change committed while the other side's change is being taken in is not
// overwritten; both versions are kept.
func TestImportKeepsAConcurrentEdit(t *testing.T) {
	for _, occurrence := range []bool{false, true} {
		t.Run(map[bool]string{false: "series", true: "occurrence"}[occurrence], func(t *testing.T) {
			dav := newDAV()
			lesson, _ := sample()
			dav.put("lekce.ics", lesson)
			h, _ := davHub(t, dav)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			dav.put("lekce.ics", strings.Replace(strings.Replace(lesson, "SUMMARY:Lekce\r\n", "SUMMARY:Jinde\r\n", 1), "SUMMARY:Lekce přesunutá", "SUMMARY:Jinde přesunutá", 1))
			title := "Lekce"
			if occurrence {
				title = "Lekce přesunutá"
			}
			ev := h.find(title)
			name, scope := "Moje", "all"
			if occurrence {
				scope = ""
			}
			done := make(chan error, 1)
			h.Must(h.Runner.Within(ctx, h.IDs["adam"], "event_update", "event.update", ops.Change, func(c *ops.Call) error {
				if _, _, err := calendar.Update(ctx, c, calendar.UpdateIn{ID: ev.ID, Version: ev.Version, Title: &name, Scope: scope}); err != nil {
					return err
				}
				go func() { done <- h.s.Sync(ctx, h.binding) }()
				h.blocked(1)
				return nil
			}))
			<-done
			if got := strings.Join(h.events("2027-03-20", 30), "|"); !strings.Contains(got, "Moje") || h.status().Conflicts != 1 {
				t.Errorf("%d conflicts: %s", h.status().Conflicts, got)
			}
		})
	}
}

// One resource the server refuses to give out is not a deleted one.
func TestPartialListingDeletesNothing(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
	dav.put("b.ics", single2027("b@x", "Akce b", "20270111"))
	h, front := davHub(t, dav)
	h.sync()
	front.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" {
			return false
		}
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` + response(davCal+"a.ics", "<d:getetag>\"1\"</d:getetag>") +
			`<d:response><d:href>` + davCal + `b.ics</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response></d:multistatus>`))
		return true
	})
	h.Advance(fullAge + 1)
	h.sync()
	if got := h.events("2027-01-11", 1); len(got) != 1 {
		t.Errorf("cancelled: %v", got)
	}
}

// Google lists only the asked range: what moved out of it is still there.
func TestGoogleMovedOutOfRange(t *testing.T) {
	g := newGoogle()
	at := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "a", Summary: "Zájezd", Start: at("2027-01-10T09:00:00+01:00"), End: at("2027-01-10T10:00:00+01:00")})
	g.set(gEvent{ID: "b", Summary: "Zubař", Start: at("2027-01-11T09:00:00+01:00"), End: at("2027-01-11T10:00:00+01:00")})
	h, _ := googleHub(t, g)
	h.sync()
	g.set(gEvent{ID: "a", Summary: "Zájezd", Start: at("2029-06-10T09:00:00+02:00"), End: at("2029-06-10T10:00:00+02:00")})
	h.Advance(fullAge + 1)
	h.sync()
	if got := h.events("2029-06-10", 1); len(got) != 1 {
		t.Errorf("moved: %v, before %v", got, h.events("2027-01-10", 1))
	}
	// Really deleted, and no longer listed at all.
	g.mu.Lock()
	delete(g.events, "b")
	g.mu.Unlock()
	h.Advance(fullAge + 1)
	h.sync()
	if got := h.events("2027-01-11", 1); len(got) != 0 {
		t.Errorf("deleted: %v", got)
	}
}

// A subscription that stays empty for a day lost its last event for real.
func TestEmptiedSubscription(t *testing.T) {
	feed := &fakeFeed{}
	feed.set(single2027("a@x", "Akce a", "20270110"), 0)
	server := httptest.NewServer(feed)
	defer server.Close()
	h := connect(t, NewAccount{Provider: ICS, URL: server.URL + "/a.ics", AllowPrivate: true})
	h.sync()
	feed.set(vcal(), 0)
	for _, after := range []time.Duration{0, time.Hour} {
		h.Advance(after)
		if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrEmpty) {
			t.Fatalf("after %v: %v", after, err)
		}
	}
	// A reading with content in between starts the count again.
	feed.set(single2027("a@x", "Akce a", "20270110"), 0)
	h.sync()
	feed.set(vcal(), 0)
	h.Advance(fullAge)
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrEmpty) {
		t.Fatal("at once: ", err)
	}
	h.Advance(fullAge)
	h.sync()
	if got := h.events("2027-01-10", 1); len(got) != 0 {
		t.Errorf("still here: %v", got)
	}
}

func seedLesson(g *fakeGoogle) {
	at := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "lekce", Summary: "Lekce", Start: at("2027-03-22T17:00:00+01:00"), End: at("2027-03-22T18:00:00+01:00"),
		Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE;TZID=Europe/Prague:20270405T170000"}})
	g.set(gEvent{ID: "lekce_20270329T150000Z", SeriesID: "lekce", Original: at("2027-03-29T17:00:00+02:00"), Summary: "Lekce přesunutá",
		Start: at("2027-03-30T18:00:00+02:00"), End: at("2027-03-30T19:00:00+02:00")})
}

func (h hub) renameMoved(to string) {
	h.T.Helper()
	moved := h.find("Lekce přesunutá")
	famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": moved.ID, "version": moved.Version, "title": to})
}

// An occurrence changed over there after the reading is not overwritten.
func TestGoogleKeepsAChangedOccurrence(t *testing.T) {
	g := newGoogle()
	seedLesson(g)
	h, front := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.renameMoved("Z Hubu")
	const id = "lekce_20270329T150000Z"
	var once sync.Once
	front.set(func(_ http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, id) {
			once.Do(func() {
				g.mu.Lock()
				e := *g.events[id]
				g.mu.Unlock()
				e.Summary = "Z Googlu"
				g.set(e)
			})
		}
		return false
	})
	master := g.events["lekce"].ETag
	_ = h.s.Sync(ctx, h.binding)
	if g.events[id].Summary != "Z Googlu" {
		t.Fatalf("overwritten: %q", g.events[id].Summary)
	}
	if g.events["lekce"].ETag != master {
		t.Error("the unchanged series was written")
	}
	h.sync()
	if h.status().Conflicts != 1 {
		t.Errorf("conflicts %d", h.status().Conflicts)
	}
}

// A write that stopped halfway is finished later and is no conflict.
func TestGoogleFinishesAPartialWrite(t *testing.T) {
	g := newGoogle()
	seedLesson(g)
	h, front := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	h.renameMoved("Náhrada")
	front.set(func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPatch && strings.Contains(r.URL.Path, "lekce_") {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})
	if err := h.s.Sync(ctx, h.binding); !errors.Is(err, ErrRemote) {
		t.Fatal(err)
	}
	front.set(nil)
	h.sync()
	h.sync()
	if h.status().Conflicts != 0 || g.events["lekce"].Summary != "Klavír" || g.events["lekce_20270329T150000Z"].Summary != "Náhrada" {
		t.Errorf("%d conflicts, %q, %q", h.status().Conflicts, g.events["lekce"].Summary, g.events["lekce_20270329T150000Z"].Summary)
	}
}

// Two subscriptions bringing the same event at once make one.
func TestSameEventFromTwoAtOnce(t *testing.T) {
	feed := &fakeFeed{}
	feed.set(single2027("a@x", "Akce a", "20270110"), 0)
	server := httptest.NewServer(feed)
	defer server.Close()
	h := connect(t, NewAccount{Provider: ICS, URL: server.URL + "/a.ics", AllowPrivate: true})
	other, err := h.s.Connect(ctx, h.IDs["adam"], NewAccount{Provider: ICS, URL: server.URL + "/b.ics", AllowPrivate: true})
	h.Must(err)
	h.Must(h.s.Choose(ctx, h.IDs["adam"], other, Remote{Ref: "feed", Name: "Druhý"}, "family", 30, 400))
	_, bindings, err := h.s.Status(ctx, h.IDs["adam"])
	h.Must(err)
	tx, err := h.Pool.Begin(ctx)
	h.Must(err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	// Nothing can be inserted yet, so both get as far as they can together.
	_, err = tx.Exec(ctx, `LOCK TABLE events IN SHARE MODE`)
	h.Must(err)
	var wg sync.WaitGroup
	for _, b := range bindings {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.s.Sync(ctx, b.ID); err != nil {
				t.Error(err)
			}
		}()
	}
	h.blocked(2)
	h.Must(tx.Commit(ctx))
	wg.Wait()
	all := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-01-10", "days": 1}).Items
	if len(all) != 1 {
		t.Errorf("imported %d times", len(all))
	}
}

// An event in the second reading of the repeated hour, and one that ends there,
// come back from the other side exactly as they went.
func TestRepeatedHourRoundTrip(t *testing.T) {
	check := func(t *testing.T, h hub, reread func()) {
		h.SetClock("2026-10-20 10:00")
		h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
		for title, term := range map[string][2]string{
			"Druhé čtení": {"2026-10-25T02:15:00+01:00", "2026-10-25T02:45:00+01:00"},
			"Končí v něm": {"2026-10-25T02:00:00+02:00", "2026-10-25T02:00:00+01:00"},
		} {
			famtest.Do[calendar.Saved](h.World, "adam", "event_create",
				famtest.Args{"title": title, "start": term[0], "end": term[1], "calendar": h.cal})
		}
		h.sync()
		reread()
		h.Advance(fullAge + 1)
		h.sync()
		h.sync()
		got := []string{}
		for _, title := range []string{"Druhé čtení", "Končí v něm"} {
			ev := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2026-10-25", "days": 1, "query": title}).Items[0]
			got = append(got, ev.TimeZone+" "+ev.StartAt.UTC().Format("15:04")+"-"+ev.EndAt.UTC().Format("15:04"))
		}
		want := []string{"Europe/Prague 01:15-01:45", "Europe/Prague 00:00-01:00"}
		if !slices.Equal(got, want) || h.status().Conflicts != 0 || !strings.Contains(h.status().LastChange, "přijato 0, odesláno 0") {
			t.Errorf("%v, %d conflicts, %s", got, h.status().Conflicts, h.status().LastChange)
		}
	}
	t.Run("caldav", func(t *testing.T) {
		dav := newDAV()
		h, _ := davHub(t, dav)
		check(t, h, func() { // the same text under new tags is read again
			dav.mu.Lock()
			defer dav.mu.Unlock()
			for href, o := range dav.items {
				dav.set(href, o.data)
			}
		})
	})
	t.Run("google", func(t *testing.T) {
		g := newGoogle()
		h, _ := googleHub(t, g)
		check(t, h, func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, e := range g.events {
				g.store(*e)
			}
		})
	})
}

// The second 02:15 of the autumn change stays the second one.
func TestGoogleRepeatedHour(t *testing.T) {
	g := newGoogle()
	at := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "n", Summary: "Noční", Start: at("2027-10-31T02:15:00+01:00"), End: at("2027-10-31T02:45:00+01:00")})
	h, _ := googleHub(t, g)
	h.sync()
	ev := h.find("Noční")
	if ev.StartAt == nil || ev.StartAt.UTC().Format("15:04") != "01:15" || !strings.HasSuffix(ev.Start, "T02:15") {
		t.Fatalf("read: %s %s %v", ev.Start, ev.TimeZone, ev.StartAt)
	}
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Noční", "Směna")
	h.sync()
	h.sync()
	got, err := time.Parse(time.RFC3339, g.events["n"].Start.DateTime)
	h.Must(err)
	if got.UTC().Format("15:04") != "01:15" || h.status().Conflicts != 0 {
		t.Errorf("written %s, %d conflicts", g.events["n"].Start.DateTime, h.status().Conflicts)
	}
}

// E9: a run that started with the old password fails late. It changes neither
// the state nor the time of the next run, which is at once.
func TestLateFailureAfterNewPassword(t *testing.T) {
	dav := newDAV()
	h, front := davHub(t, dav)
	h.sync()
	f, entered, release := hold(t, func(*http.Request) bool { return true })
	front.set(f)
	var old error
	done := make(chan struct{})
	go func() { old = h.s.Sync(ctx, h.binding); close(done) }()
	wait(t, entered, "no request")
	dav.mu.Lock()
	dav.secret = "nove-heslo"
	dav.mu.Unlock()
	h.Must(h.s.SetPassword(ctx, h.IDs["adam"], h.status().AccountID, "nove-heslo"))
	release()
	wait(t, done, "old run")
	if old == nil {
		t.Fatal("the old password still works")
	}
	var due bool
	h.Must(h.Pool.QueryRow(ctx, `SELECT next_run<=$1 FROM cal_bindings WHERE id=$2`, h.Runner.Env.Now(), h.binding).Scan(&due))
	if b := h.status(); !due || b.LastError != "" {
		t.Errorf("due %v, error %q", due, b.LastError)
	}
}

// E9: and it writes nothing out any more.
func TestNothingIsWrittenAfterNewPassword(t *testing.T) {
	dav := newDAV()
	dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
	h, front := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Akce a", "Hub a")
	f, entered, release := hold(t, func(*http.Request) bool { return true })
	front.set(f)
	done := make(chan struct{})
	go func() { _ = h.s.Sync(ctx, h.binding); close(done) }()
	wait(t, entered, "no request")
	h.Must(h.s.SetPassword(ctx, h.IDs["adam"], h.status().AccountID, "heslo"))
	release()
	wait(t, done, "old run")
	if dav.puts != 0 {
		t.Fatalf("the old run wrote %d times", dav.puts)
	}
	h.sync()
	if dav.puts != 1 {
		t.Errorf("%d writes", dav.puts)
	}
}

// E10: the secret is sealed for the account, however its id was written.
func TestAccountIDInCapitals(t *testing.T) {
	t.Run("password", func(t *testing.T) {
		h, _ := davHub(t, newDAV())
		account := h.status().AccountID
		h.Must(h.s.SetPassword(ctx, h.IDs["adam"], strings.ToUpper(account), "heslo"))
		h.sync()
		h.Must(h.s.SetPassword(ctx, h.IDs["adam"], account, "heslo"))
	})
	t.Run("google sign-in", func(t *testing.T) {
		h, _ := googleHub(t, newGoogle())
		h.Must(h.s.SignIn(ctx, h.IDs["adam"], strings.ToUpper(h.status().AccountID), "kod", "http://hub/back"))
		h.sync()
	})
}
