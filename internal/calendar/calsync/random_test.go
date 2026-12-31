package calsync

// Random sequences of what both sides and the Hub's owner can do, with fixed
// seeds. A failure names its seed and steps.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
)

type chaos struct {
	hub
	dav    *fakeDAV
	front  *hooked
	rnd    *rand.Rand
	there  map[string]string // file name -> uid
	title  map[string]string // uid -> title on the server
	people map[string]string // uid -> who the Hub was last told it concerns
	day    map[string]int
	steps  []string
	next   int
}

func (w *chaos) serve(name, uid string) {
	d := fmt.Sprintf("202701%02d", w.day[uid])
	w.dav.put(name, vcal(block("UID:"+uid, "DTSTART;TZID=Europe/Prague:"+d+"T170000", "DTEND;TZID=Europe/Prague:"+d+"T180000", "SUMMARY:"+w.title[uid])))
	w.there[name] = uid
}

func (w *chaos) fresh() string {
	w.next++
	uid := fmt.Sprintf("u%d@x", w.next)
	w.title[uid], w.day[uid] = fmt.Sprintf("Akce %d", w.next), 5+w.rnd.IntN(20)
	return uid
}

func (w *chaos) name() string {
	w.next++
	return fmt.Sprintf("f%d.ics", w.next)
}

// active are the events of the calendar as a person sees them.
func (w *chaos) active() (out []calendar.Event) {
	w.T.Helper()
	for _, ev := range famtest.Do[calendar.List](w.World, "adam", "event_list", famtest.Args{"from": "2027-01-01", "days": 31, "calendar": w.cal}).Items {
		full := famtest.Do[calendar.Event](w.World, "adam", "event_get", famtest.Args{"id": ev.ID})
		if full.Status == calendar.Active {
			out = append(out, full)
		}
	}
	slices.SortFunc(out, func(a, b calendar.Event) int { return strings.Compare(a.Title+a.ID, b.Title+b.ID) })
	return out
}

func (w *chaos) uid(id string) (uid string) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, `SELECT uid FROM events WHERE object_id=$1`, id).Scan(&uid))
	return uid
}

func (w *chaos) failf(format string, a ...any) {
	w.T.Helper()
	w.T.Fatalf(format+"\nsteps:\n  "+"%s", append(a, strings.Join(w.steps, "\n  "))...)
}

// always holds after every step.
func (w *chaos) always() {
	w.T.Helper()
	seen := map[string]bool{}
	for _, ev := range w.active() {
		uid := w.uid(ev.ID)
		if uid == "kept@x" {
			continue
		}
		if seen[uid] {
			w.failf("%s is here twice", uid)
		}
		seen[uid] = true
		if got := strings.Join(ev.People, "+"); got != w.people[uid] {
			w.failf("%s %q concerns %q, told %q", uid, ev.Title, got, w.people[uid])
		}
	}
	var twice int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM notices WHERE state IN ('planned','sent') GROUP BY principal_id,object_id,at HAVING count(*)>1) x`).Scan(&twice))
	if twice != 0 {
		w.failf("%d moments told twice", twice)
	}
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM event_prep p JOIN todos t ON t.object_id=p.todo_id
		WHERE t.status='open' GROUP BY p.event_id,p.day HAVING count(*)>1) x`).Scan(&twice))
	if twice != 0 {
		w.failf("%d events prepared twice", twice)
	}
}

// settled holds once both sides had their say: they agree, or a person is shown
// both versions.
func (w *chaos) settled() {
	w.T.Helper()
	list, err := w.s.Conflicts(ctx, w.IDs["adam"])
	w.Must(err)
	open := map[string]Conflict{}
	for _, c := range list {
		open[w.uid(c.EventID)] = c
	}
	here := map[string]calendar.Event{}
	for _, ev := range w.active() {
		here[w.uid(ev.ID)] = ev
	}
	there := map[string]string{} // uid -> title
	for name, uid := range w.there {
		text := w.dav.get(name)
		_, rest, _ := strings.Cut(text, "SUMMARY:")
		there[uid], _, _ = strings.Cut(rest, "\r")
	}
	for uid := range maps.Keys(maps.Clone(here)) {
		if _, ok := there[uid]; !ok && !open[uid].Remote.Deleted {
			w.failf("%s %q is only here, conflicts %+v", uid, here[uid].Title, list)
		}
	}
	for uid, title := range there {
		ev, ok := here[uid]
		c, conflict := open[uid]
		switch {
		case !ok && !(conflict && c.Hub.Deleted && c.Remote.Title == title):
			w.failf("%s %q is missing here, conflicts %+v", uid, title, list)
		case ok && !conflict && ev.Title != title:
			w.failf("%s is %q here and %q there", uid, ev.Title, title)
		case ok && conflict && (c.Hub.Title != ev.Title || c.Remote.Title != title):
			w.failf("%s shows %q/%q, is %q/%q", uid, c.Hub.Title, c.Remote.Title, ev.Title, title)
		}
	}
}

// names are the files on the server, in a fixed order.
func (w *chaos) names() []string {
	out := slices.Sorted(maps.Keys(w.there))
	return slices.DeleteFunc(out, func(name string) bool { return name == "kept.ics" })
}

func (w *chaos) step() {
	w.T.Helper()
	pick := func() (string, bool) {
		names := w.names()
		if len(names) == 0 {
			return "", false
		}
		return names[w.rnd.IntN(len(names))], true
	}
	event := func() (calendar.Event, bool) {
		list := slices.DeleteFunc(w.active(), func(ev calendar.Event) bool { return w.uid(ev.ID) == "kept@x" })
		if len(list) == 0 {
			return calendar.Event{}, false
		}
		return list[w.rnd.IntN(len(list))], true
	}
	// The files the server held are read back: the Hub may have written there.
	w.reread()
	say := func(format string, a ...any) { w.steps = append(w.steps, fmt.Sprintf(format, a...)) }
	switch w.rnd.IntN(17) {
	case 0:
		name, uid := w.name(), w.fresh()
		w.serve(name, uid)
		say("server adds %s as %s", uid, name)
	case 1:
		if name, ok := pick(); ok {
			uid := w.there[name]
			w.next++
			w.title[uid] = fmt.Sprintf("Akce %d", w.next)
			w.serve(name, uid)
			say("server renames %s to %q", uid, w.title[uid])
		}
	case 2:
		if name, ok := pick(); ok {
			say("server deletes %s at %s", w.there[name], name)
			w.dav.remove(name)
			delete(w.there, name)
		}
	case 3:
		if name, ok := pick(); ok {
			uid, to := w.there[name], w.name()
			w.serve(to, uid)
			w.dav.remove(name)
			delete(w.there, name)
			say("server moves %s from %s to %s", uid, name, to)
		}
	case 4:
		names := w.names()
		if len(names) > 1 {
			i := w.rnd.IntN(len(names))
			a, b := names[i], names[(i+1)%len(names)]
			ua, ub := w.there[a], w.there[b]
			w.serve(a, ub)
			w.serve(b, ua)
			say("server swaps %s and %s", ua, ub)
		}
	case 5:
		if name, ok := pick(); ok {
			old, uid := w.there[name], w.fresh()
			if w.rnd.IntN(2) == 0 { // the old one goes to another address
				to := w.name()
				w.serve(to, old)
				say("server moves %s to %s", old, to)
			}
			w.serve(name, uid)
			say("server puts %s where %s was", uid, old)
		}
	case 6:
		if ev, ok := event(); ok {
			w.next++
			title := fmt.Sprintf("Akce %d", w.next)
			famtest.Do[calendar.Saved](w.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version, "title": title})
			say("hub renames %s to %q", w.uid(ev.ID), title)
		}
	case 7:
		if ev, ok := event(); ok {
			who := []string{"Adam", "Bára"}[w.rnd.IntN(2)]
			famtest.Do[calendar.Saved](w.World, "adam", "event_update", famtest.Args{"id": ev.ID, "version": ev.Version,
				"people": []string{who}, "remind_before": []int{60 * (1 + w.rnd.IntN(48))}, "prepare": w.rnd.IntN(2) == 0})
			w.people[w.uid(ev.ID)] = who
			say("hub sets %s to concern %s", w.uid(ev.ID), who)
		}
	case 8:
		if ev, ok := event(); ok {
			famtest.Do[calendar.Saved](w.World, "adam", "event_cancel", famtest.Args{"id": ev.ID, "version": ev.Version})
			say("hub cancels %s", w.uid(ev.ID))
		}
	case 9:
		w.front.set(func(rw http.ResponseWriter, _ *http.Request) bool {
			rw.WriteHeader(http.StatusInternalServerError)
			return true
		})
		if err := w.s.Sync(context.Background(), w.binding); !errors.Is(err, ErrRemote) {
			w.failf("a synchronisation during the outage: %v", err)
		}
		w.front.set(nil)
		say("outage")
	case 10:
		d := time.Duration(w.rnd.IntN(3*3600))*time.Second + 12345*time.Millisecond
		w.Advance(d)
		w.tick()
		say("%s pass", d)
	case 11:
		on := w.rnd.IntN(2) == 0
		w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, on))
		say("tasks on: %v", on)
	case 12:
		list, err := w.s.Conflicts(ctx, w.IDs["adam"])
		w.Must(err)
		if len(list) > 0 {
			c := list[w.rnd.IntN(len(list))]
			keep := w.rnd.IntN(2) == 0
			say("decide %s: the Hub's version %v", w.uid(c.EventID), keep)
			w.Must(w.s.Resolve(ctx, w.IDs["adam"], c.ID, keep, c.Seen))
			// The same answer sent again finds nothing to decide.
			if err := w.s.Resolve(ctx, w.IDs["adam"], c.ID, keep, c.Seen); domain.AsError(err).Code != domain.ErrNotFound.Code {
				w.failf("decided twice: %v", err)
			}
		}
	case 13: // reading works, writing does not
		refused := 0
		w.front.set(func(rw http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodPut && r.Method != http.MethodDelete {
				return false
			}
			refused++
			rw.WriteHeader(http.StatusInternalServerError)
			return true
		})
		err := w.s.Sync(context.Background(), w.binding)
		w.front.set(nil)
		if (err != nil) != (refused > 0) || err != nil && !errors.Is(err, ErrRemote) {
			w.failf("refused %d writes: %v", refused, err)
		}
		say("sync, %d writes fail", refused)
	default:
		w.sync()
		say("sync")
	}
}

// reread brings the test's picture of the server up to what the Hub wrote there.
func (w *chaos) reread() {
	w.dav.mu.Lock()
	defer w.dav.mu.Unlock()
	clear(w.there)
	for href, o := range w.dav.items {
		_, rest, _ := strings.Cut(o.data, "UID:")
		uid, _, _ := strings.Cut(rest, "\r")
		_, rest, _ = strings.Cut(o.data, "SUMMARY:")
		w.title[uid], _, _ = strings.Cut(rest, "\r")
		w.there[strings.TrimPrefix(href, davCal)] = uid
		if w.day[uid] == 0 {
			w.day[uid] = 10
		}
	}
}

func (w *chaos) tick() {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func TestRandomSynchronisation(t *testing.T) {
	// Repeating events, for both providers that are written to; see
	// random_series_test.go.
	for _, run := range []struct {
		google bool
		seed   uint64
	}{{false, 18}, {false, 16}, {true, 16}, {true, 55}} {
		t.Run(fmt.Sprint("series google ", run.google, " seed ", run.seed), func(t *testing.T) {
			// The fake Google is reached through addresses of the package.
			if !run.google {
				t.Parallel()
			}
			runSeries(t, run.google, run.seed, 30)
		})
	}
	// Single events moving between the addresses of a CalDAV server.
	for _, seed := range []uint64{0, 2, 6, 7, 10} {
		t.Run(fmt.Sprint("seed ", seed), func(t *testing.T) {
			t.Parallel()
			runChaos(t, seed)
		})
	}
}

func runChaos(t *testing.T, seed uint64) {
	dav := newDAV()
	h, front := davHub(t, dav)
	w := &chaos{hub: h, dav: dav, front: front, rnd: rand.New(rand.NewPCG(seed, 1)),
		there: map[string]string{}, title: map[string]string{}, people: map[string]string{}, day: map[string]int{}}
	// One event nobody touches: a server emptied altogether is refused as a
	// fault, which is tested elsewhere.
	dav.put("kept.ics", single2027("kept@x", "Zůstává", "20270130"))
	w.sync()
	w.Must(w.s.SetWrite(ctx, w.IDs["adam"], w.binding, true))
	for range 2 {
		w.serve(w.name(), w.fresh())
	}
	w.sync()
	for range 30 {
		w.step()
		w.always()
	}
	w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, true))
	w.sync()
	w.Advance(25*time.Hour + 12345*time.Millisecond)
	w.sync()
	w.sync()
	w.tick()
	w.reread()
	w.steps = append(w.steps, "settle")
	w.always()
	w.settled()
}
