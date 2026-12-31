package calsync

// Faults found by the fourth review.

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// An expired sync position leads to a listing limited by dates, which says
// nothing about what moved out of them.
func TestExpiredPositionDeletesNothing(t *testing.T) {
	g := newGoogle()
	at := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	g.set(gEvent{ID: "a", Summary: "Zájezd", Start: at("2027-01-10T09:00:00+01:00"), End: at("2027-01-10T10:00:00+01:00")})
	g.set(gEvent{ID: "b", Summary: "Zubař", Start: at("2027-01-11T09:00:00+01:00"), End: at("2027-01-11T10:00:00+01:00")})
	h, _ := googleHub(t, g)
	h.sync()
	g.set(gEvent{ID: "a", Summary: "Zájezd", Start: at("2029-06-10T09:00:00+02:00"), End: at("2029-06-10T10:00:00+02:00")})
	g.mu.Lock()
	g.gone = g.rev + 1
	g.mu.Unlock()
	h.sync()
	if got := h.events("2029-06-10", 1); len(got) != 1 {
		t.Errorf("moved: %v, before %v", got, h.events("2027-01-10", 1))
	}
}

// An occurrence that becomes an exception over there just before our write is
// not overwritten.
func TestGoogleKeepsANewException(t *testing.T) {
	const id = "lekce_20270412T150000Z"
	moment := func(s string) *gTime { return &gTime{DateTime: s, TimeZone: "Europe/Prague"} }
	original := moment("2027-04-12T17:00:00+02:00")
	for name, foreign := range map[string]gEvent{
		"title":     {Summary: "Z Googlu", Start: original, End: moment("2027-04-12T18:00:00+02:00")},
		"length":    {Summary: "Lekce", Start: original, End: moment("2027-04-12T19:00:00+02:00")},
		"cancelled": {Summary: "Lekce", Status: "cancelled", Start: original, End: moment("2027-04-12T18:00:00+02:00")},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGoogle()
			seedLesson(g)
			h, front := googleHub(t, g)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			ev := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-04-12", "days": 1, "calendar": h.cal}).Items[0]
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": "Z Hubu", "scope": "this", "occurrence": ev.Occurrence})
			e := foreign
			e.ID, e.SeriesID, e.Original = id, "lekce", original
			var once sync.Once
			front.set(func(_ http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, id) {
					once.Do(func() { g.set(e) })
				}
				return false
			})
			_ = h.s.Sync(ctx, h.binding)
			g.mu.Lock()
			got := g.events[id].Summary
			g.mu.Unlock()
			if got != e.Summary {
				t.Fatalf("overwritten: %q", got)
			}
			h.sync()
			if h.status().Conflicts != 1 {
				t.Errorf("conflicts %d", h.status().Conflicts)
			}
		})
	}
}

// Two versions that differ only in length must not read the same.
func TestConflictTellsTheLength(t *testing.T) {
	day, err := recur.ParseDate("2027-07-05")
	if err != nil {
		t.Fatal(err)
	}
	for name, pair := range map[string][2]calendar.Spec{
		"all day": {{AllDay: true, Date: day, Days: 2}, {AllDay: true, Date: day, Days: 3}},
		"timed":   {{Date: day, Time: "09:00", TZ: "Europe/Prague", Minutes: 60}, {Date: day, Time: "09:00", TZ: "Europe/Prague", Minutes: 90}},
	} {
		if a, b := version(pair[0]).When, version(pair[1]).When; a == b {
			t.Errorf("%s, main event: both %q", name, a)
		}
		of := func(s calendar.Spec) calendar.Resource {
			return calendar.Resource{Overrides: map[string]calendar.Spec{"2027-07-05": s}}
		}
		if a, b := differences(of(pair[0]), of(pair[1])); len(a) != 1 || a[0] == b[0] {
			t.Errorf("%s, occurrence: %q and %q", name, a, b)
		}
	}
	if got := version(calendar.Spec{AllDay: true, Date: day, Days: 3}).When; !strings.Contains(got, "2027-07-07") {
		t.Errorf("last day: %q", got)
	}
}

// A module switched off before a request starts stops it, also while the write
// waits for its turn.
func TestNoWriteAfterTheModuleIsOff(t *testing.T) {
	for name, switchOff := range map[string]func(t *testing.T, h hub, front *hooked, run func()){
		// The switch is confirmed while the write waits for the binding.
		"while waiting": func(t *testing.T, h hub, front *hooked, run func()) {
			// The run has its claim before the lock is taken.
			f, entered, release := hold(t, func(*http.Request) bool { return true })
			front.set(f)
			run()
			wait(t, entered, "no request")
			tx, err := h.Pool.Begin(ctx)
			h.Must(err)
			defer tx.Rollback(context.Background()) //nolint:errcheck
			h.Must(lockWrites(ctx, tx, h.binding))
			release()
			h.blocked(1)
			h.Must(h.Runner.SetModule(ctx, h.IDs["adam"], domain.ModCalendar, false))
			h.Must(tx.Commit(ctx))
		},
		// The switch is under way, not yet confirmed.
		"under way": func(t *testing.T, h hub, _ *hooked, run func()) {
			tx, err := h.Pool.BeginTx(ctx, pgx.TxOptions{})
			h.Must(err)
			defer tx.Rollback(context.Background()) //nolint:errcheck
			_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mcp-withdraw',0))`)
			h.Must(err)
			_, err = tx.Exec(ctx, `INSERT INTO settings(key,value) VALUES('modules','{"calendar":false}')
				ON CONFLICT (key) DO UPDATE SET value=settings.value || excluded.value`)
			h.Must(err)
			run()
			h.blocked(1)
			h.Must(tx.Commit(ctx))
		},
	} {
		t.Run(name, func(t *testing.T) {
			dav := newDAV()
			dav.put("a.ics", single2027("a@x", "Akce a", "20270110"))
			h, front := davHub(t, dav)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			h.rename("Akce a", "Hub a")
			done := make(chan struct{})
			switchOff(t, h, front, func() { go func() { _ = h.s.Sync(ctx, h.binding); close(done) }() })
			wait(t, done, "sync")
			dav.mu.Lock()
			defer dav.mu.Unlock()
			if dav.puts != 0 {
				t.Errorf("%d writes", dav.puts)
			}
		})
	}
}

// A calendar the owner cannot read is listed only so that it can be managed.
func TestStatusHidesAnUnreadableCalendar(t *testing.T) {
	h, _ := conflictHub(t)
	_, err := h.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`, h.Spaces["family"], h.IDs["adam"].Principal.ID)
	h.Must(err)
	b := h.status()
	if b.ID != h.binding || b.Conflicts != 0 || strings.Contains(b.Calendar+b.RemoteName+b.LastChange, "Rodina") || b.LastChange != "" {
		t.Errorf("told: %+v", b)
	}
}

// A listing with an error inside does not say that what it leaves out is gone;
// that is asked by name.
func TestPartialListingAsksByName(t *testing.T) {
	for name, refusal := range map[string]string{
		"refused item": `<d:response><d:href>` + davCal + `b.ics</d:href><d:status>HTTP/1.1 403 Forbidden</d:status></d:response>`,
		"refused properties": `<d:response><d:href>` + davCal + `b.ics</d:href><d:propstat><d:prop><d:getetag/></d:prop>` +
			`<d:status>HTTP/1.1 500 Internal Server Error</d:status></d:propstat></d:response>`,
		"cut short": `<d:response><d:href>` + davCal + `</d:href><d:status>HTTP/1.1 507 Insufficient Storage</d:status></d:response>`,
	} {
		t.Run(name, func(t *testing.T) {
			dav := newDAV()
			for i, id := range []string{"a", "b", "c", "d"} {
				dav.put(id+".ics", single2027(id+"@x", "Akce "+id, "2027011"+string(rune('0'+i))))
			}
			h, front := davHub(t, dav)
			h.sync()
			dav.remove("d.ics")
			front.set(func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != "PROPFIND" || r.Header.Get("Depth") != "1" {
					return false
				}
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = w.Write([]byte(`<?xml version="1.0"?><d:multistatus xmlns:d="DAV:">` +
					response(davCal+"a.ics", "<d:getetag>\"1\"</d:getetag>") + refusal + `</d:multistatus>`))
				return true
			})
			h.Advance(fullAge + 1)
			h.sync()
			got := h.events("2027-01-10", 4)
			want := []string{"Akce a", "Akce b", "Akce c"}
			if !slices.EqualFunc(got, want, strings.HasSuffix) {
				t.Errorf("left: %v", got)
			}
		})
	}
}

// An occurrence nobody touched over there is written as before, also after the
// clock change and together with a change of the series.
func TestGoogleWritesAnUntouchedOccurrence(t *testing.T) {
	for name, series := range map[string]bool{"occurrence only": false, "with the series": true} {
		t.Run(name, func(t *testing.T) {
			g := newGoogle()
			seedLesson(g)
			h, _ := googleHub(t, g)
			h.sync()
			h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
			if series {
				h.rename("Lekce", "Klavír")
			}
			ev := famtest.Do[calendar.List](h.World, "adam", "event_list", famtest.Args{"from": "2027-04-12", "days": 1, "calendar": h.cal}).Items[0]
			famtest.Do[calendar.Saved](h.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": "Z Hubu",
				"scope": "this", "occurrence": ev.Occurrence})
			h.sync()
			g.mu.Lock()
			defer g.mu.Unlock()
			if e := g.events["lekce_20270412T150000Z"]; e == nil || e.Summary != "Z Hubu" {
				t.Errorf("not written: %+v", e)
			}
		})
	}
}
