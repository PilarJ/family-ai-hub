package calsync

// Faults found by the fifth review.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"

	"github.com/jackc/pgx/v5"
)

// writeHub has one local change waiting to be written to each of two events.
func writeHub(t *testing.T) (hub, *fakeDAV, *hooked) {
	t.Helper()
	dav := newDAV()
	dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
	dav.put("b.ics", single2027("b@x", "Akce b", "20270111"))
	h, front := davHub(t, dav)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Akce a", "Hub a")
	h.rename("Akce b", "Hub b")
	return h, dav, front
}

func isPut(r *http.Request) bool { return r.Method == http.MethodPut }

// removeMember takes the owner out of the family, as the web does.
func (h hub) removeMember() error {
	return pgx.BeginFunc(ctx, h.Pool, func(tx pgx.Tx) error {
		if err := db.LockWithdrawals(ctx, tx); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`,
			h.Spaces["family"], h.IDs["adam"].Principal.ID)
		return err
	})
}

// F3: a switch off or withdrawal is not confirmed while a request is under way,
// and nobody but it waits.
func TestSwitchOffWaitsForTheWrite(t *testing.T) {
	for name, withdraw := range map[string]func(h hub) error{
		"module off": func(h hub) error { return h.Runner.SetModule(ctx, h.IDs["adam"], domain.ModCalendar, false) },
		"membership": hub.removeMember,
	} {
		t.Run(name, func(t *testing.T) {
			h, dav, front := writeHub(t)
			f, entered, release := hold(t, isPut)
			front.set(f)
			synced, withdrawn := make(chan struct{}), make(chan struct{})
			go func() { _ = h.s.Sync(ctx, h.binding); close(synced) }()
			wait(t, entered, "no write")
			var err error
			go func() { err = withdraw(h); close(withdrawn) }()
			h.blocked(1)
			select {
			case <-withdrawn:
				t.Fatal("confirmed while a write was under way")
			default:
			}
			// Ordinary work goes on meanwhile.
			famtest.Do[calendar.Saved](h.World, "adam", "event_create", famtest.Args{"title": "Jiná", "start": "2027-02-01T09:00"})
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

// While a withdrawal is under way a write is put off to the next run.
func TestWriteIsPutOffForAWithdrawal(t *testing.T) {
	h, dav, _ := writeHub(t)
	tx, err := h.Pool.Begin(ctx)
	h.Must(err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	h.Must(db.LockWithdrawals(ctx, tx))
	done := make(chan struct{})
	go func() { err = h.s.Sync(ctx, h.binding); close(done) }()
	wait(t, done, "sync")
	if dav.puts != 0 {
		t.Fatalf("%d writes", dav.puts)
	}
	h.Must(tx.Commit(ctx))
	if b := h.status(); b.LastError != "" {
		t.Errorf("error %q", b.LastError)
	}
	h.Advance(2 * time.Minute)
	h.Must(h.s.Tick(ctx))
	if dav.puts != 2 {
		t.Errorf("%d writes afterwards", dav.puts)
	}
}

// A server that does not answer a write does not make a withdrawal fail: the
// request gives up before the database gives up waiting.
func TestSlowWriteDoesNotFailAWithdrawal(t *testing.T) {
	h, _, front := writeHub(t)
	f, entered, release := hold(t, isPut)
	front.set(f)
	synced := make(chan struct{})
	go func() { _ = h.s.Sync(ctx, h.binding); close(synced) }()
	wait(t, entered, "no write")
	var err error
	withdrawn := make(chan struct{})
	go func() { err = h.Runner.SetModule(ctx, h.IDs["adam"], domain.ModCalendar, false); close(withdrawn) }()
	// It waits for the request, and the request gives up on its own.
	h.waits(withdrawn)
	select {
	case <-withdrawn:
	case <-time.After(2 * writeTimeout):
		t.Fatal("timeout: withdrawal")
	}
	h.Must(err)
	release()
	wait(t, synced, "sync")
}

// G4: two claims made at the same moment of the clock are still two.
func TestEveryClaimIsItsOwn(t *testing.T) {
	h, dav, front := writeHub(t)
	var mu sync.Mutex
	var gates []chan struct{}
	entered := make(chan struct{}, 2)
	front.set(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method != "PROPFIND" && r.Method != "REPORT" {
			return false
		}
		mu.Lock()
		if len(gates) == 2 {
			mu.Unlock()
			return false
		}
		g := make(chan struct{})
		gates = append(gates, g)
		mu.Unlock()
		entered <- struct{}{}
		<-g
		return false
	})
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, g := range gates {
			select {
			case <-g:
			default:
				close(g)
			}
		}
	})
	open := func(i int) {
		mu.Lock()
		defer mu.Unlock()
		close(gates[i])
	}
	first, second := make(chan struct{}), make(chan struct{})
	go func() { _ = h.s.Sync(ctx, h.binding); close(first) }()
	wait(t, entered, "first run")
	h.Must(h.s.SetPassword(ctx, h.IDs["adam"], h.status().AccountID, "heslo"))
	go func() { _ = h.s.Sync(ctx, h.binding); close(second) }()
	wait(t, entered, "second run")
	open(0)
	wait(t, first, "first run")
	var held bool
	h.Must(h.Pool.QueryRow(ctx, `SELECT lease_until IS NOT NULL FROM cal_bindings WHERE id=$1`, h.binding).Scan(&held))
	if dav.puts != 0 || !held {
		t.Errorf("the old run wrote %d times, the new claim held: %v", dav.puts, held)
	}
	open(1)
	wait(t, second, "second run")
}

// G5: what the other side confirmed is remembered even when a new sign-in ends
// the run right after.
func TestSignInDuringOwnWriteIsNoConflict(t *testing.T) {
	g := newGoogle()
	seedLesson(g)
	h, front := googleHub(t, g)
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	h.rename("Lekce", "Klavír")
	h.renameMoved("Náhrada")
	account := h.status().AccountID
	var once sync.Once
	front.set(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "lekce_") {
			once.Do(func() {
				if err := h.s.SignIn(ctx, h.IDs["adam"], account, "kod", "http://hub/back"); err != nil {
					t.Error(err)
				}
			})
		}
		return false
	})
	_ = h.s.Sync(ctx, h.binding)
	front.set(nil)
	h.sync()
	h.sync()
	if h.status().Conflicts != 0 || g.events["lekce"].Summary != "Klavír" || g.events["lekce_20270329T150000Z"].Summary != "Náhrada" {
		t.Errorf("%d conflicts, %q, %q", h.status().Conflicts, g.events["lekce"].Summary, g.events["lekce_20270329T150000Z"].Summary)
	}
}

// A8: a listing that leaves an item out without saying anything may only hide
// it from us; it is asked for by name.
func TestHiddenItemIsNotDeleted(t *testing.T) {
	gone := func(href string) string {
		return `<d:response><d:href>` + href + `</d:href><d:status>HTTP/1.1 404 Not Found</d:status></d:response>`
	}
	for name, c := range map[string]struct {
		full    bool
		listing func() string
	}{
		"full": {true, func() string { return response(davCal+"a.ics", "<d:getetag>\"1\"</d:getetag>") }},
		"incremental": {false, func() string {
			return gone(davCal+"b.ics") + gone(davCal+"c.ics") + "<d:sync-token>tok-99</d:sync-token>"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			dav := newDAV()
			for i, id := range []string{"a", "b", "c"} {
				dav.put(id+".ics", single2027(id+"@x", "Akce "+id, "2027011"+string(rune('0'+i))))
			}
			h, front := davHub(t, dav)
			h.sync()
			dav.remove("c.ics")
			front.set(func(w http.ResponseWriter, r *http.Request) bool {
				listing := r.Method == "PROPFIND" && r.Header.Get("Depth") == "1"
				if !c.full {
					listing = r.Method == "REPORT"
				}
				switch {
				case listing:
					w.WriteHeader(http.StatusMultiStatus)
					_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` + c.listing() + `</d:multistatus>`))
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "b.ics"):
					w.WriteHeader(http.StatusForbidden)
				default:
					return false
				}
				return true
			})
			if c.full {
				h.Advance(fullAge + 1)
			}
			h.sync()
			if got := h.events("2027-01-10", 4); !slices.EqualFunc(got, []string{"Akce a", "Akce b"}, strings.HasSuffix) {
				t.Errorf("left: %v", got)
			}
		})
	}
}

// F8: a series that does not start or end on a whole minute still takes a
// change of one occurrence.
func TestGoogleWritesASeriesWithSeconds(t *testing.T) {
	for name, span := range map[string][2]string{
		"end":   {"2027-03-22T17:00:00+01:00", "2027-03-22T18:00:30+01:00"},
		"start": {"2027-03-22T17:00:30+01:00", "2027-03-22T18:00:30+01:00"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoogle()
			g.set(gEvent{ID: "lekce", Summary: "Lekce", Start: &gTime{DateTime: span[0], TimeZone: "Europe/Prague"},
				End: &gTime{DateTime: span[1], TimeZone: "Europe/Prague"}, Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4"}})
			h, _ := googleHub(t, g)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			ev := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-04-12", "days": 1, "calendar": h.cal}).Items[0]
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": "Z Hubu",
				"scope": "this", "occurrence": ev.Occurrence})
			h.sync()
			// H6: a new title leaves both times as they were, to the second.
			ev = h.find("Lekce")
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": "Klavír", "scope": "all"})
			h.sync()
			g.mu.Lock()
			defer g.mu.Unlock()
			// The clock of the household, before and after the change of the clocks.
			times := func(e *gEvent) {
				t.Helper()
				for i, x := range []*gTime{e.Start, e.End} {
					got, err := time.Parse(time.RFC3339, x.DateTime)
					if want := span[i][11:19]; err != nil || got.In(famtest.Prague).Format("15:04:05") != want {
						t.Errorf("%s: %s, want %s", e.ID, x.DateTime, want)
					}
				}
			}
			times(g.events["lekce"])
			for id, e := range g.events {
				if strings.HasPrefix(id, "lekce_20270412T") && e.Summary == "Z Hubu" {
					times(e)
					return
				}
			}
			t.Errorf("not written: %d events", len(g.events))
		})
	}
}
