package calsync

// Random changes of repeating events on both sides, for both providers that can
// be written to, with modules switching off and two workers at once. The sides
// are compared by the occurrences a person would see in them, worked out here
// without the code under test. A failure names its provider, seed and steps.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"familyhub/internal/calendar"
	"familyhub/internal/calendar/ical"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

const (
	wall  = "20060102T150405"
	seenF = "2027-03-01" // the window both sides are compared in, over both changes of time
	seenN = 270
)

type part struct {
	title   string
	start   time.Time
	minutes int
	off     bool // cancelled
}

// rec is one event of the outside calendar, single or repeating.
type rec struct {
	uid, title      string
	start           time.Time // in its zone
	minutes         int
	freq            string
	interval, count int
	until           time.Time
	ex              map[string]bool
	over            map[string]part // by the original wall time in the zone
}

func (r rec) clone() rec {
	r.ex, r.over = maps.Clone(r.ex), maps.Clone(r.over)
	if r.ex == nil {
		r.ex = map[string]bool{}
	}
	if r.over == nil {
		r.over = map[string]part{}
	}
	return r
}

// keys are the original starts of a series, cancelled ones included.
func (r rec) keys() (out []time.Time) {
	if r.freq == "" {
		return []time.Time{r.start}
	}
	step := max(r.interval, 1)
	if r.freq == "WEEKLY" {
		step *= 7
	}
	for i := 0; i < 400; i++ {
		d := r.start.AddDate(0, 0, i*step)
		if r.count > 0 && i >= r.count || !r.until.IsZero() && d.After(r.until) || d.Year() > 2027 {
			break
		}
		out = append(out, d)
	}
	return out
}

func span(from time.Time, minutes int, title string) string {
	return from.UTC().Format(time.RFC3339) + " " + from.Add(time.Duration(minutes)*time.Minute).UTC().Format(time.RFC3339) + " " + title
}

func inWindow(at time.Time, household *time.Location) bool {
	d := at.In(household).Format("2006-01-02")
	from, _ := time.Parse("2006-01-02", seenF)
	return d >= seenF && d < from.AddDate(0, 0, seenN).Format("2006-01-02")
}

func (r rec) occurrences(household *time.Location) (out []string) {
	for _, d := range r.keys() {
		k := d.Format(wall)
		p := part{title: r.title, start: d, minutes: r.minutes}
		if o, ok := r.over[k]; ok {
			p = o
		} else if r.ex[k] {
			continue
		}
		if !p.off && inWindow(p.start, household) {
			out = append(out, span(p.start, p.minutes, p.title))
		}
	}
	slices.Sort(out)
	return out
}

// outside is the other calendar as its own owner sees and changes it.
type outside interface {
	read() map[string]rec // by uid
	write(r rec)
	remove(uid string)
}

// davSide keeps one file per event.
type davSide struct {
	w   *series
	dav *fakeDAV
}

func (s davSide) files() map[string]string { // uid -> name
	s.dav.mu.Lock()
	defer s.dav.mu.Unlock()
	out := map[string]string{}
	for href, o := range s.dav.items {
		_, rest, _ := strings.Cut(o.data, "UID:")
		uid, _, _ := strings.Cut(rest, "\r")
		if _, twice := out[uid]; twice {
			out[uid+" again"] = strings.TrimPrefix(href, davCal)
			continue
		}
		out[uid] = strings.TrimPrefix(href, davCal)
	}
	return out
}

func (s davSide) read() map[string]rec {
	s.w.T.Helper()
	out := map[string]rec{}
	for key, name := range s.files() {
		text := s.dav.get(name)
		root, err := ical.Parse([]byte(text))
		s.w.Must(err)
		r := rec{ex: map[string]bool{}, over: map[string]part{}}
		moment := func(p ical.Prop, v string) time.Time {
			loc := time.UTC
			if tz := p.Param("TZID"); tz != "" {
				l, err := time.LoadLocation(tz)
				s.w.Must(err)
				loc = l
			}
			layout := wall
			if strings.HasSuffix(v, "Z") {
				layout, loc = wall+"Z", time.UTC
			}
			at, err := time.ParseInLocation(layout, v, loc)
			s.w.Must(err)
			return at
		}
		read := func(c *ical.Component) part {
			p := part{title: c.Text("SUMMARY"), off: c.Text("STATUS") == "CANCELLED"}
			from, ok := c.Get("DTSTART")
			if !ok {
				s.w.failf("no start:\n%s", text)
			}
			p.start = moment(from, from.Value)
			to, ok := c.Get("DTEND")
			if !ok {
				s.w.failf("no end:\n%s", text)
			}
			p.minutes = int(moment(to, to.Value).Sub(p.start) / time.Minute)
			return p
		}
		var overrides []*ical.Component
		for _, c := range root.Children {
			if c.Name != "VEVENT" {
				continue
			}
			if _, ok := c.Get("RECURRENCE-ID"); ok {
				overrides = append(overrides, c)
				continue
			}
			p := read(c)
			r.uid, r.title, r.start, r.minutes = c.Text("UID"), p.title, p.start, p.minutes
			if p.off {
				r.title = ""
			}
			for _, line := range c.Props {
				switch line.Name {
				case "RRULE":
					for field := range strings.SplitSeq(line.Value, ";") {
						k, v, _ := strings.Cut(field, "=")
						switch k {
						case "FREQ":
							r.freq = v
						case "INTERVAL":
							r.interval, _ = strconv.Atoi(v)
						case "COUNT":
							r.count, _ = strconv.Atoi(v)
						case "UNTIL":
							if len(v) == 8 {
								v += "T235959"
							}
							r.until = moment(line, v)
						case "BYDAY":
							if v != strings.ToUpper(r.start.Weekday().String()[:2]) {
								s.w.failf("a rule the test cannot read: %s", line.Value)
							}
						case "WKST":
						default:
							s.w.failf("a rule the test cannot read: %s", line.Value)
						}
					}
				case "EXDATE":
					for v := range strings.SplitSeq(line.Value, ",") {
						r.ex[moment(line, v).In(r.start.Location()).Format(wall)] = true
					}
				case "RDATE":
					s.w.failf("an added date nobody added:\n%s", text)
				}
			}
		}
		for _, c := range overrides {
			p, _ := c.Get("RECURRENCE-ID")
			r.over[moment(p, p.Value).In(r.start.Location()).Format(wall)] = read(c)
		}
		if strings.HasSuffix(key, " again") {
			s.w.failf("%s is on the server twice:\n%s", r.uid, text)
		}
		out[r.uid] = r
	}
	return out
}

func (s davSide) write(r rec) {
	zone := r.start.Location().String()
	at := func(name string, t time.Time) string {
		return name + ";TZID=" + t.Location().String() + ":" + t.Format(wall)
	}
	event := func(p part, extra ...string) string {
		lines := []string{"UID:" + r.uid, at("DTSTART", p.start), at("DTEND", p.start.Add(time.Duration(p.minutes)*time.Minute)), "SUMMARY:" + p.title}
		if p.off {
			lines = append(lines, "STATUS:CANCELLED")
		}
		return block(append(lines, extra...)...)
	}
	var extra []string
	if r.freq != "" {
		rule := "RRULE:FREQ=" + r.freq + ";INTERVAL=" + strconv.Itoa(max(r.interval, 1))
		if r.count > 0 {
			rule += ";COUNT=" + strconv.Itoa(r.count)
		}
		if !r.until.IsZero() {
			rule += ";UNTIL=" + r.until.UTC().Format(wall) + "Z"
		}
		extra = append(extra, rule)
	}
	for _, k := range slices.Sorted(maps.Keys(r.ex)) {
		extra = append(extra, "EXDATE;TZID="+zone+":"+k)
	}
	blocks := []string{event(part{title: r.title, start: r.start, minutes: r.minutes}, extra...)}
	for _, k := range slices.Sorted(maps.Keys(r.over)) {
		blocks = append(blocks, event(r.over[k], "RECURRENCE-ID;TZID="+zone+":"+k))
	}
	name, ok := s.files()[r.uid]
	if !ok {
		s.w.next++
		name = fmt.Sprintf("s%d.ics", s.w.next)
	}
	s.dav.put(name, vcal(blocks...))
}

func (s davSide) remove(uid string) { s.dav.remove(s.files()[uid]) }

// googleSide keeps a series and each of its changed occurrences apart.
type googleSide struct {
	w *series
	g *fakeGoogle
}

func (s googleSide) all() (masters map[string]gEvent, parts map[string][]gEvent) {
	s.g.mu.Lock()
	defer s.g.mu.Unlock()
	masters, parts = map[string]gEvent{}, map[string][]gEvent{}
	for _, id := range slices.Sorted(maps.Keys(s.g.events)) {
		e := *s.g.events[id]
		if e.SeriesID != "" {
			parts[e.SeriesID] = append(parts[e.SeriesID], e)
		} else if e.Status != "cancelled" {
			masters[id] = e
		}
	}
	return masters, parts
}

func (s googleSide) read() map[string]rec {
	s.w.T.Helper()
	out := map[string]rec{}
	masters, parts := s.all()
	moment := func(t *gTime, zone string) time.Time {
		at, err := time.Parse(time.RFC3339, t.DateTime)
		s.w.Must(err)
		if t.TimeZone != "" {
			zone = t.TimeZone
		}
		loc, err := time.LoadLocation(zone)
		s.w.Must(err)
		return at.In(loc)
	}
	for id, e := range masters {
		// The same event is found by the identity it was given.
		uid := identityOf(e)
		if _, twice := out[uid]; twice {
			s.w.failf("%s is on the server twice", uid)
		}
		r := rec{uid: uid, title: e.Summary, start: moment(e.Start, "UTC"), ex: map[string]bool{}, over: map[string]part{}}
		r.minutes = int(moment(e.End, "UTC").Sub(r.start) / time.Minute)
		if len(e.Recurrence) > 0 {
			// The lines are those of iCalendar; let the other side read them.
			dav := newDAV()
			lines := append([]string{"UID:" + uid, "DTSTART;TZID=" + r.start.Location().String() + ":" + r.start.Format(wall),
				"DTEND;TZID=" + r.start.Location().String() + ":" + r.start.Add(time.Duration(r.minutes)*time.Minute).Format(wall), "SUMMARY:x"}, e.Recurrence...)
			dav.put("x.ics", vcal(block(lines...)))
			x := davSide{s.w, dav}.read()[uid]
			r.freq, r.interval, r.count, r.until, r.ex = x.freq, x.interval, x.count, x.until, x.ex
		}
		for _, p := range parts[id] {
			k := moment(p.Original, r.start.Location().String()).In(r.start.Location()).Format(wall)
			if p.Status == "cancelled" {
				r.over[k] = part{off: true}
				continue
			}
			from := moment(p.Start, "UTC")
			r.over[k] = part{title: p.Summary, start: from, minutes: int(moment(p.End, "UTC").Sub(from) / time.Minute)}
		}
		out[uid] = r
	}
	return out
}

func (s googleSide) id(uid string) string {
	masters, _ := s.all()
	for id, e := range masters {
		if identityOf(e) == uid {
			return id
		}
	}
	return ""
}

func gAt(t time.Time) *gTime {
	return &gTime{DateTime: t.Format(time.RFC3339), TimeZone: t.Location().String()}
}

func (s googleSide) write(r rec) {
	master := gEvent{ID: s.id(r.uid), Summary: r.title, Start: gAt(r.start), End: gAt(r.start.Add(time.Duration(r.minutes) * time.Minute))}
	if master.ID == "" {
		master.ID = strings.TrimSuffix(r.uid, "@google.com")
	} else {
		masters, _ := s.all()
		master.ICalUID = masters[master.ID].ICalUID
	}
	if master.ICalUID == "" {
		master.ICalUID = r.uid
	}
	if r.freq != "" {
		rule := "RRULE:FREQ=" + r.freq + ";INTERVAL=" + strconv.Itoa(max(r.interval, 1))
		if r.count > 0 {
			rule += ";COUNT=" + strconv.Itoa(r.count)
		}
		if !r.until.IsZero() {
			rule += ";UNTIL=" + r.until.UTC().Format(wall) + "Z"
		}
		master.Recurrence = []string{rule}
		for _, k := range slices.Sorted(maps.Keys(r.ex)) {
			master.Recurrence = append(master.Recurrence, "EXDATE;TZID="+r.start.Location().String()+":"+k)
		}
	}
	keep := map[string]bool{}
	var parts []gEvent
	for k, p := range r.over {
		at, err := time.ParseInLocation(wall, k, r.start.Location())
		s.w.Must(err)
		e := gEvent{ID: master.ID + "_" + at.UTC().Format(wall) + "Z", SeriesID: master.ID, ICalUID: master.ICalUID, Original: gAt(at), Summary: r.title,
			Start: gAt(at), End: gAt(at.Add(time.Duration(r.minutes) * time.Minute))}
		if p.off {
			e.Status = "cancelled"
		} else {
			e.Summary, e.Start, e.End = p.title, gAt(p.start), gAt(p.start.Add(time.Duration(p.minutes)*time.Minute))
		}
		keep[e.ID] = true
		parts = append(parts, e)
	}
	s.g.mu.Lock()
	for id, e := range s.g.events {
		if e.SeriesID == master.ID && !keep[id] {
			delete(s.g.events, id)
		}
	}
	s.g.mu.Unlock()
	for _, p := range parts {
		s.g.set(p)
	}
	s.g.set(master)
}

func (s googleSide) remove(uid string) {
	id := s.id(uid)
	_, parts := s.all()
	for _, e := range append(parts[id], gEvent{ID: id}) {
		s.g.mu.Lock()
		next := *s.g.events[e.ID]
		next.Status = "cancelled"
		s.g.store(next)
		s.g.mu.Unlock()
	}
}

type series struct {
	hub
	front  *hooked
	out    outside
	rnd    *rand.Rand
	prague *time.Location
	steps  []string
	next   int
	// by is who created an event in the Hub, by its identity: told about it
	// while it names nobody, whoever changes it later.
	by map[string]string
}

func (w *series) failf(format string, a ...any) {
	w.T.Helper()
	w.T.Fatalf(format+"\nsteps:\n  "+"%s", append(a, strings.Join(w.steps, "\n  "))...)
}

func (w *series) say(format string, a ...any) { w.steps = append(w.steps, fmt.Sprintf(format, a...)) }

func (w *series) title() string {
	w.next++
	return fmt.Sprintf("Akce %d", w.next)
}

// here are the occurrences of the calendar as a person sees them.
func (w *series) here() (out []calendar.Event) {
	w.T.Helper()
	list := famtest.Do[calendar.List](w.World, "adam", "event_list", famtest.Args{"from": seenF, "days": seenN, "calendar": w.cal, "limit": 500})
	if list.More {
		w.failf("too many occurrences")
	}
	for _, ev := range list.Items {
		if ev.Status == calendar.Active && ev.Title != "Zůstává" {
			out = append(out, ev)
		}
	}
	return out
}

func (w *series) uid(id string) (uid string) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce((SELECT l.uid FROM cal_links l WHERE l.object_id=coalesce(e.master_id, e.object_id) AND l.note<>'parked' LIMIT 1), e.uid)
		FROM events e WHERE e.object_id=$1`, id).Scan(&uid))
	return uid
}

func (w *series) always() {
	w.T.Helper()
	// A person is not told twice at one moment about the same work: an event
	// with its changed occurrences and the task it blocks time for.
	var what string
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(object_id::text, ' '), '') FROM events
		WHERE status='active' AND todo_id IS NOT NULL AND (rule IS NOT NULL OR cardinality(rdates)>0)`).Scan(&what))
	if what != "" {
		w.failf("a series blocks time for a task: %s", what)
	}
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(work||' at '||at::text, '; '), '') FROM (
		SELECT string_agg(n.kind||' '||n.key||' '||n.occurrence||' '||n.object_id::text, ', ') AS work, d.at
		FROM deliveries d JOIN notices n ON n.id=d.notice_id LEFT JOIN events e ON e.object_id=n.object_id
		WHERE d.state IN ('sent','confirmed')
		GROUP BY coalesce(e.todo_id, e.master_id, e.object_id, n.object_id), n.principal_id, d.channel, d.at HAVING count(*)>1) x`).Scan(&what))
	if what != "" {
		w.failf("told twice: %s", what)
	}
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(event_id::text, ' '), '') FROM (SELECT p.event_id FROM event_prep p JOIN todos t ON t.object_id=p.todo_id
		WHERE t.status='open' GROUP BY p.event_id,p.day HAVING count(*)>1) x`).Scan(&what))
	if what != "" {
		w.failf("prepared twice: %s", what)
	}
	// What was prepared stays linked to the record it is prepared for.
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(p.event_id::text||' '||p.occurrence, ' '), '') FROM event_prep p
		WHERE p.todo_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM object_links l WHERE l.from_id=p.todo_id AND l.to_id=p.event_id AND l.relation='about')`).Scan(&what))
	if what != "" {
		w.failf("prepared but not about its event: %s", what)
	}
	rows, err := w.Pool.Query(ctx, `SELECT DISTINCT n.object_id::text, n.principal_id::text FROM notices n JOIN events e ON e.object_id=n.object_id
		WHERE n.kind='event' AND n.state='planned' AND e.pickup_id IS NULL AND NOT EXISTS(SELECT 1 FROM event_people x WHERE x.event_id=e.object_id)`)
	w.Must(err)
	told, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Event, Who string }])
	w.Must(err)
	for _, n := range told {
		who := w.by[w.uid(n.Event)]
		if who == "" {
			who = "adam" // came from the calendar over there
		}
		if n.Who != w.IDs[who].Principal.ID {
			w.failf("%s names nobody, was made by %s and reminds somebody else", w.uid(n.Event), who)
		}
	}
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(n::text, ' '), '') FROM (SELECT notice_id AS n FROM deliveries
		WHERE state IN ('sent','confirmed') GROUP BY notice_id, channel, at HAVING count(*)>1) x`).Scan(&what))
	if what != "" {
		w.failf("delivered twice: %s", what)
	}
}

func (w *series) hubSides() map[string][]string {
	w.T.Helper()
	out := map[string][]string{}
	for _, ev := range w.here() {
		uid := w.uid(ev.ID)
		out[uid] = append(out[uid], span(*ev.StartAt, int(ev.EndAt.Sub(*ev.StartAt)/time.Minute), ev.Title))
	}
	for _, list := range out {
		slices.Sort(list)
	}
	return out
}

func (w *series) thereSides() map[string][]string {
	w.T.Helper()
	out := map[string][]string{}
	for uid, r := range w.out.read() {
		if list := r.occurrences(w.prague); len(list) > 0 && r.title != "Zůstává" {
			out[uid] = list
		}
	}
	return out
}

func (w *series) conflicts() []Conflict {
	w.T.Helper()
	list, err := w.s.Conflicts(ctx, w.IDs["adam"])
	w.Must(err)
	return list
}

// agree holds once both sides had their say: every event is the same in both, or
// a person is shown that it is not.
func (w *series) agree() {
	w.T.Helper()
	open := map[string]Conflict{}
	for _, c := range w.conflicts() {
		open[w.uid(c.EventID)] = c
	}
	here, there, server := w.hubSides(), w.thereSides(), w.out.read()
	uids := slices.Collect(maps.Keys(here))
	for uid := range there {
		if _, ok := here[uid]; !ok {
			uids = append(uids, uid)
		}
	}
	slices.Sort(uids)
	for _, uid := range uids {
		c, conflict := open[uid]
		switch {
		case conflict:
			if r, ok := server[uid]; ok && !c.Remote.Deleted && c.Remote.Title != r.title {
				w.failf("%s: the conflict shows %q over there, it is %q", uid, c.Remote.Title, r.title)
			}
		case !slices.Equal(here[uid], there[uid]):
			w.failf("%s differs without a conflict\n here:\n  %s\n there:\n  %s", uid,
				strings.Join(here[uid], "\n  "), strings.Join(there[uid], "\n  "))
		}
	}
}

func (w *series) tick() error { return (&notify.Worker{Runner: w.Runner}).Tick(ctx) }

// both runs two workers of one kind at once.
func (w *series) both(f func() error) {
	w.T.Helper()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() { errs[i] = f() })
	}
	wg.Wait()
	for _, err := range errs {
		// A run may find that the other side changed under it; the next one
		// sorts it out, which settle and agree then hold it to.
		if err != nil && !errors.Is(err, ErrPrecondition) {
			w.failf("a worker: %v", err)
		}
	}
}

// synced is one worker's turn; with the module off it has nothing to do.
func (w *series) synced() error {
	err := w.s.Sync(context.Background(), w.binding)
	if errors.Is(err, errOff) {
		return nil
	}
	return err
}

// there is a change made in the other calendar.
func (w *series) there() {
	w.T.Helper()
	all := w.out.read()
	uids := slices.Sorted(maps.Keys(all))
	uids = slices.DeleteFunc(uids, func(uid string) bool { return all[uid].title == "Zůstává" })
	if len(uids) == 0 || w.rnd.IntN(8) == 0 {
		w.next++
		r := rec{uid: fmt.Sprintf("n%d@x", w.next), title: w.title(), minutes: 60,
			start: time.Date(2027, 3, 10+w.rnd.IntN(12), 9+w.rnd.IntN(10), 0, 0, 0, w.prague)}.clone()
		if w.rnd.IntN(4) > 0 {
			r.freq, r.interval, r.count = "WEEKLY", 1+w.rnd.IntN(5), 3+w.rnd.IntN(8)
		}
		w.out.write(r)
		w.say("there: new %s %q %s %s/%d x%d", r.uid, r.title, r.start.Format(wall), r.freq, r.interval, r.count)
		return
	}
	r := all[uids[w.rnd.IntN(len(uids))]].clone()
	keys := r.keys()
	if len(keys) == 0 {
		return
	}
	at := keys[w.rnd.IntN(len(keys))]
	k := at.Format(wall)
	p, changed := r.over[k]
	if !changed {
		p = part{title: r.title, start: at, minutes: r.minutes}
	}
	// What changes the times of a whole series forgets its exceptions.
	reshape := func() { r.ex, r.over = map[string]bool{}, map[string]part{} }
	kind := w.rnd.IntN(11)
	if r.freq == "" && kind >= 4 && kind < 10 {
		kind %= 4 // a single event has no occurrences to change
	}
	switch kind {
	case 10: // a single event starts repeating, a series stops
		if r.freq == "" {
			r.freq, r.interval, r.count = "WEEKLY", 1+w.rnd.IntN(3), 2+w.rnd.IntN(5)
		} else {
			r.freq, r.interval, r.count, r.until = "", 0, 0, time.Time{}
		}
		reshape()
		w.say("there: %s repeats %q now", r.uid, r.freq)
	case 0:
		r.title = w.title()
		w.say("there: %s renamed %q", r.uid, r.title)
	case 1:
		r.start = r.start.Add(time.Duration(1+w.rnd.IntN(3)) * time.Hour)
		reshape()
		w.say("there: %s starts %s", r.uid, r.start.Format(wall))
	case 2:
		r.minutes = 30 * (1 + w.rnd.IntN(5))
		w.say("there: %s lasts %d", r.uid, r.minutes)
	case 3:
		zones := []string{"Europe/Prague", "Europe/London", "America/New_York"}
		loc, err := time.LoadLocation(zones[w.rnd.IntN(3)])
		w.Must(err)
		// The same wall time elsewhere.
		t := r.start
		r.start = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, loc)
		reshape()
		w.say("there: %s zone %s", r.uid, loc)
	case 4:
		if p.off { // a cancelled one comes back at its time
			p = part{start: at, minutes: r.minutes}
		}
		p.title, p.off = w.title(), false
		delete(r.ex, k)
		r.over[k] = p
		w.say("there: %s at %s retitled %q", r.uid, k, p.title)
	case 5:
		p.start, p.off = p.start.Add(time.Duration(1+w.rnd.IntN(50))*time.Hour), false
		if p.title == "" {
			p.title, p.minutes, p.start = r.title, r.minutes, at.Add(26*time.Hour)
		}
		delete(r.ex, k)
		r.over[k] = p
		w.say("there: %s at %s moved to %s", r.uid, k, p.start.Format(wall))
	case 6:
		delete(r.over, k)
		r.ex[k] = true
		w.say("there: %s at %s cancelled", r.uid, k)
	case 7:
		r.interval, r.count, r.until = 1+w.rnd.IntN(4), 2+w.rnd.IntN(9), time.Time{}
		reshape()
		w.say("there: %s rule %d x%d", r.uid, r.interval, r.count)
	case 8: // this and the following become another series
		if !at.After(r.start) {
			return
		}
		next := r.clone()
		w.next++
		next.uid, next.title, next.start = fmt.Sprintf("n%d@x", w.next), w.title(), at.Add(time.Duration(w.rnd.IntN(3))*time.Hour)
		next.ex, next.over, next.count, next.until = map[string]bool{}, map[string]part{}, 2+w.rnd.IntN(5), time.Time{}
		r.count, r.until = 0, at.Add(-time.Second)
		maps.DeleteFunc(r.ex, func(x string, _ bool) bool { return x >= k })
		maps.DeleteFunc(r.over, func(x string, _ part) bool { return x >= k })
		w.out.write(next)
		w.say("there: %s split at %s, the rest is %s %q", r.uid, k, next.uid, next.title)
	case 9:
		w.out.remove(r.uid)
		w.say("there: %s deleted", r.uid)
		return
	}
	w.out.write(r)
}

// inHub is a change made in the Hub.
func (w *series) inHub() {
	w.T.Helper()
	list := w.here()
	if len(list) == 0 || w.rnd.IntN(8) == 0 {
		start := time.Date(2027, 3, 10+w.rnd.IntN(12), 9+w.rnd.IntN(10), 0, 0, 0, w.prague)
		who := []string{"adam", "bara"}[w.rnd.IntN(2)]
		args := famtest.Args{"title": w.title(), "start": start.Format("2006-01-02T15:04"), "calendar": w.cal,
			"remind_before": []int{60}, "prepare": w.rnd.IntN(3) == 0}
		if w.rnd.IntN(2) == 0 {
			args["people"] = []string{"adam"}
		}
		if w.rnd.IntN(4) > 0 {
			args["repeat"] = famtest.Args{"freq": "weekly", "interval": 1 + w.rnd.IntN(5), "count": 3 + w.rnd.IntN(8)}
		}
		if w.rnd.IntN(3) == 0 { // time blocked for a task, told at the same moment
			// A term that has passed by now is refused.
			task, err := famtest.Try[todo.Todo](w.World, who, "todo_create", famtest.Args{"title": args["title"],
				"due": args["start"], "remind_before": []int{60}})
			if err == nil {
				args["todo_id"] = task.ID
				delete(args, "repeat")
			}
		}
		ev := famtest.Do[calendar.Saved](w.World, who, "event_create", args)
		w.by[w.uid(ev.ID)] = who
		w.say("hub: %s new %s %q %s %v %v", who, w.uid(ev.ID), args["title"], args["start"], args["repeat"], args["people"])
		w.overlaps(ev)
		return
	}
	ev := list[w.rnd.IntN(len(list))]
	uid := w.uid(ev.ID)
	args := famtest.Args{"id": ev.ID, "version": ev.Version}
	if ev.Occurrence != "" {
		args["scope"], args["occurrence"] = []string{"this", "future", "all"}[w.rnd.IntN(3)], ev.Occurrence
	}
	scope, _ := args["scope"].(string)
	// Whatever is wider than one occurrence goes through the series.
	if ev.SeriesID != "" && scope != "this" {
		series := famtest.Do[calendar.Event](w.World, "adam", "event_get", famtest.Args{"id": ev.SeriesID})
		args["id"], args["version"] = series.ID, series.Version
	}
	actor := []string{"adam", "bara"}[w.rnd.IntN(2)]
	start := ev.StartAt.In(w.prague)
	op := "event_update"
	switch w.rnd.IntN(7) {
	case 0:
		args["title"] = w.title()
	case 1:
		args["start"] = start.Add(time.Duration(1+w.rnd.IntN(3)) * time.Hour).Format("2006-01-02T15:04")
	case 2:
		args["start"] = start.Format("2006-01-02T15:04")
		args["end"] = start.Add(time.Duration(30*(1+w.rnd.IntN(5))) * time.Minute).Format("2006-01-02T15:04")
	case 3:
		if scope == "" || scope == "future" || scope == "all" {
			args["repeat"] = famtest.Args{"freq": "weekly", "interval": 1 + w.rnd.IntN(4), "count": 2 + w.rnd.IntN(8)}
		} else {
			args["start"] = start.Add(time.Duration(20+w.rnd.IntN(40)) * time.Hour).Format("2006-01-02T15:04")
		}
	case 4:
		args["people"], args["remind_before"], args["prepare"] = []string{"bara"}, []int{60 * (1 + w.rnd.IntN(48))}, w.rnd.IntN(2) == 0
	default:
		op = "event_cancel"
		delete(args, "version")
	}
	saved, err := famtest.Try[calendar.Saved](w.World, actor, op, args)
	// A series split off keeps the one who made the first.
	if who := w.by[uid]; err == nil && who != "" {
		w.by[w.uid(saved.ID)] = who
		w.inherit(who)
	}
	w.say("hub: %s %s %s %v -> %v", actor, op, uid, args, err)
	if err == nil && op != "event_cancel" {
		w.overlaps(saved)
	}
	// A change the Hub refuses with a reason is fine, a fault is not.
	if err != nil && domain.AsError(err).Code != domain.ErrInvalid.Code && domain.AsError(err).Code != domain.ErrStateConflict.Code &&
		domain.AsError(err).Code != domain.ErrForbidden.Code {
		w.failf("%s: %v", op, err)
	}
}

func (w *series) module(key string, on bool) {
	w.T.Helper()
	w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], key, on))
}

func (w *series) pass(d time.Duration) {
	w.T.Helper()
	w.Advance(d)
	w.both(w.tick)
}

// remind moves the clock to the next reminder that is waiting to be said.
func (w *series) remind() {
	w.T.Helper()
	var next *time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT min(coalesce(not_before,at)) FROM notices WHERE state='planned' AND coalesce(not_before,at)>$1`, w.Clock()).Scan(&next))
	// Not so far that the first events leave the time that is synchronised.
	if next != nil && next.Sub(w.Clock()) < 5*24*time.Hour {
		w.pass(next.Sub(w.Clock()) + 12345*time.Millisecond)
		w.say("reminder at %s", next.In(w.prague).Format(wall))
	}
}

func (w *series) decide() {
	w.T.Helper()
	list := w.conflicts()
	if len(list) == 0 {
		return
	}
	c := list[w.rnd.IntN(len(list))]
	keep := w.rnd.IntN(2) == 0
	w.say("decide %s: the Hub's version %v (%+v / %+v)", w.uid(c.EventID), keep, c.Hub, c.Remote)
	if err := w.s.Resolve(ctx, w.IDs["adam"], c.ID, keep, c.Seen); err != nil {
		w.failf("decide: %v", err)
	}
}

// clash changes one and the same occurrence, or single event, on both sides at
// once and has it decided. What was decided for stays, the other side follows,
// and nothing is left to ask about.
func (w *series) clash() {
	w.T.Helper()
	for range 2 {
		w.Must(w.synced())
	}
	if len(w.conflicts()) > 0 {
		return
	}
	there := w.out.read()
	list := slices.DeleteFunc(w.here(), func(ev calendar.Event) bool {
		_, known := there[w.uid(ev.ID)]
		return !known || ev.StartAt.Before(w.Clock().Add(24*time.Hour))
	})
	if len(list) == 0 {
		return
	}
	ev := list[w.rnd.IntN(len(list))]
	uid := w.uid(ev.ID)
	r := there[uid].clone()
	args := famtest.Args{"id": ev.ID, "version": ev.Version}
	k := r.start.Format(wall)
	if ev.Occurrence != "" {
		args["scope"], args["occurrence"] = "this", ev.Occurrence
		at, err := time.ParseInLocation("2006-01-02T15:04", ev.Occurrence, r.start.Location())
		w.Must(err)
		k = at.Format(wall)
	}
	start := ev.StartAt.In(w.prague)
	op := "event_update"
	switch w.rnd.IntN(3) {
	case 0:
		args["title"] = w.title()
	case 1:
		args["start"] = start.Add(time.Duration(1+w.rnd.IntN(30)) * time.Hour).Format("2006-01-02T15:04")
	default:
		op = "event_cancel"
		delete(args, "version")
	}
	if _, err := famtest.Try[calendar.Saved](w.World, "adam", op, args); err != nil {
		w.say("clash: %s refused %v", uid, err)
		return
	}
	p, changed := r.over[k]
	if !changed {
		at, err := time.ParseInLocation(wall, k, r.start.Location())
		w.Must(err)
		p = part{title: r.title, start: at, minutes: r.minutes}
	}
	what := w.rnd.IntN(4)
	switch {
	case what == 3 && r.freq == "":
		r.freq, r.interval, r.count = "WEEKLY", 1, 3
	case what == 3:
		r.freq, r.interval, r.count, r.until, r.ex, r.over = "", 0, 0, time.Time{}, map[string]bool{}, map[string]part{}
	case r.freq == "" && what == 2:
		r.minutes += 30
	case r.freq == "" && what == 1:
		r.start = r.start.Add(2 * time.Hour)
	case r.freq == "":
		r.title = w.title()
	case what == 2:
		delete(r.over, k)
		r.ex[k] = true
	default:
		if p.off {
			p = part{title: r.title, start: p.start, minutes: r.minutes}
		}
		if what == 1 {
			p.start = p.start.Add(3 * time.Hour)
		} else {
			p.title = w.title()
		}
		delete(r.ex, k)
		r.over[k] = p
	}
	w.out.write(r)
	w.say("clash: %s at %s, hub %s %v, there %d", uid, k, op, args, what)
	w.Must(w.synced())
	keep := w.rnd.IntN(2) == 0
	before := w.hubSides()[uid]
	if !keep {
		before = w.thereSides()[uid]
	}
	asked := false
	for _, c := range w.conflicts() {
		if w.uid(c.EventID) != uid {
			continue
		}
		asked = true
		w.say("decided for the Hub %v (%+v / %+v)", keep, c.Hub, c.Remote)
		w.Must(w.s.Resolve(ctx, w.IDs["adam"], c.ID, keep, c.Seen))
	}
	for range 2 {
		w.Must(w.synced())
	}
	for _, c := range w.conflicts() {
		if w.uid(c.EventID) == uid {
			w.failf("%s: still to decide after %v: %+v / %+v", uid, asked, c.Hub, c.Remote)
		}
	}
	here, other := w.hubSides()[uid], w.thereSides()[uid]
	if !slices.Equal(here, other) {
		w.failf("%s differs after a clash\n here: %v\n there: %v", uid, here, other)
	}
	if asked && !slices.Equal(here, before) {
		w.failf("%s: decided for the Hub %v, which had %v, now %v", uid, keep, before, here)
	}
}

// prepared holds once the jobs ran: what is still to be prepared for an event
// is for a day on which it, or an occurrence of it, takes place.
func (w *series) prepared(id string) {
	w.T.Helper()
	there := map[string]bool{}
	for _, ev := range w.here() {
		if ev.ID == id || ev.SeriesID == id {
			there[ev.StartAt.In(w.prague).Format("2006-01-02")] = true
		}
	}
	var days []string
	w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(p.day::text), '{}') FROM event_prep p JOIN todos t ON t.object_id=p.todo_id
		JOIN events e ON e.object_id=p.event_id WHERE (e.object_id=$1 OR e.master_id=$1) AND t.status='open'`, id).Scan(&days))
	for _, d := range days {
		if !there[d] {
			w.failf("still to prepare for %s on %s, which is gone", id, d)
		}
	}
}

// overlaps holds after a write in the Hub: with no warning given, no occurrence
// of the written event meets another one of the same people, its own series'
// included.
func (w *series) overlaps(saved calendar.Saved) {
	w.T.Helper()
	if len(saved.Conflicts) > 0 {
		return
	}
	who := func(ev calendar.Event) []string {
		out := slices.Clone(ev.People)
		if ev.Pickup != "" {
			out = append(out, ev.Pickup)
		}
		if len(out) == 0 && ev.SpaceKind == domain.SpacePrivate {
			out = []string{"the author"}
		}
		return out
	}
	list := w.here()
	until := w.Clock().AddDate(0, 0, 30)
	for _, a := range list {
		if a.ID != saved.ID || a.StartAt.Before(w.Clock().AddDate(0, 0, 1)) || a.StartAt.After(until) {
			continue
		}
		for _, b := range list {
			if a.ID == b.ID && a.Occurrence == b.Occurrence || a.EndAt == nil || b.EndAt == nil || !a.StartAt.Before(*b.EndAt) || !b.StartAt.Before(*a.EndAt) {
				continue
			}
			if slices.ContainsFunc(who(a), func(p string) bool { return slices.Contains(who(b), p) }) {
				w.failf("no word of %s %s meeting %s %s %q", a.ID, a.When, b.ID, b.When, b.Title)
			}
		}
	}
}

// meanwhile is a run during which the other side changes something right after
// the Hub's first write there.
func (w *series) meanwhile() {
	w.T.Helper()
	wrote, done := false, false
	w.front.set(func(_ http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == "/token":
		case r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodPost:
			wrote = true
		case wrote && !done:
			done = true
			w.there()
		}
		return false
	})
	err := w.s.Sync(context.Background(), w.binding)
	w.front.set(nil)
	if err != nil && !errors.Is(err, ErrPrecondition) && !errors.Is(err, errOff) {
		w.failf("a run with a change meanwhile: %v", err)
	}
	w.say("sync, changed meanwhile: %v (%v)", done, err)
}

func (w *series) step() {
	w.T.Helper()
	switch n := w.rnd.IntN(31); {
	case n >= 28:
		w.inHub()
		w.meanwhile()
	case n >= 25:
		w.clash()
	case n >= 22:
		w.remind()
	case n < 5:
		w.there()
	case n < 10:
		w.inHub()
	case n < 14:
		w.both(w.synced)
		w.say("sync")
	case n < 16:
		d := time.Duration(w.rnd.IntN(4*24*3600))*time.Second + 12345*time.Millisecond
		w.pass(d)
		w.say("%s pass", d)
	case n == 16:
		w.decide()
	case n == 17: // tasks off for a while
		// Also over the day of something prepared and cancelled meanwhile.
		day := w.Clock().In(w.prague).AddDate(0, 0, 2)
		args := famtest.Args{"title": w.title(), "start": day.Format("2006-01-02") + "T10:00", "calendar": w.cal, "prepare": true}
		if w.rnd.IntN(3) > 0 {
			args["repeat"] = famtest.Args{"freq": "daily", "count": 2 + w.rnd.IntN(3)}
		}
		near := famtest.Do[calendar.Saved](w.World, "adam", "event_create", args)
		w.module(domain.ModTodo, false)
		gone := famtest.Args{"id": near.ID, "version": near.Version}
		op := "event_cancel"
		if args["repeat"] != nil {
			gone["scope"] = []string{"all", "future", "this"}[w.rnd.IntN(3)]
			if gone["scope"] != "all" {
				gone["occurrence"] = day.AddDate(0, 0, w.rnd.IntN(2)).Format("2006-01-02") + "T10:00"
			}
			if w.rnd.IntN(3) == 0 {
				op = "event_update"
				delete(gone, "occurrence")
				gone["scope"], gone["repeat"] = "all", famtest.Args{"freq": "daily", "interval": 2, "count": 1 + w.rnd.IntN(2)}
			}
		}
		famtest.Do[any](w.World, "adam", op, gone)
		if w.rnd.IntN(2) == 0 {
			w.pass(72*time.Hour + 12345*time.Millisecond)
		}
		w.there()
		w.both(w.synced)
		w.pass(90*time.Minute + 12345*time.Millisecond)
		w.module(domain.ModTodo, true)
		w.say("tasks were off")
		// The job waits while a message is on its way: give it more turns.
		for range 3 {
			w.pass(2*time.Hour + 12345*time.Millisecond)
		}
		w.prepared(near.ID)
	case n == 18: // the calendar off for a while
		w.module(domain.ModCalendar, false)
		w.there()
		w.both(w.synced)
		w.pass(90*time.Minute + 12345*time.Millisecond)
		w.module(domain.ModCalendar, true)
		w.say("calendar was off")
	case n == 19: // writing stops working partway
		left, refused := w.rnd.IntN(3), 0
		w.front.set(func(rw http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet || r.URL.Path == "/token" || r.Method == "PROPFIND" || r.Method == "REPORT" {
				return false
			}
			if left > 0 {
				left--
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
		w.say("sync, %d writes fail", refused)
	default:
		w.there()
		w.inHub()
		w.say("both, unsynchronised")
	}
}

func runSeries(t *testing.T, google bool, seed uint64, steps int) {
	w := &series{rnd: rand.New(rand.NewPCG(seed, 2)), by: map[string]string{}}
	kept := time.Date(2027, 11, 1, 12, 0, 0, 0, time.UTC)
	var err error
	w.prague, err = time.LoadLocation("Europe/Prague")
	if err != nil {
		t.Fatal(err)
	}
	// One event nobody touches: a calendar emptied altogether is refused as a fault.
	if google {
		g := newGoogle()
		g.set(gEvent{ID: "kept", Summary: "Zůstává", Start: gAt(kept), End: gAt(kept.Add(time.Hour))})
		w.hub, w.front = googleHub(t, g)
		w.out = googleSide{w, g}
	} else {
		dav := newDAV()
		dav.put("kept.ics", single2027("kept@x", "Zůstává", "20271101"))
		w.hub, w.front = davHub(t, dav)
		w.out = davSide{w, dav}
	}
	w.SetClock("2027-03-08 09:00")
	w.Must(w.synced())
	w.Must(w.s.SetWrite(ctx, w.IDs["adam"], w.binding, true))
	for range 2 {
		w.there()
		w.inHub()
	}
	w.Must(w.synced())
	w.Must(w.synced())
	w.agree()
	for range steps {
		w.step()
		w.always()
	}
	settle := func() {
		w.T.Helper()
		for range 3 {
			w.pass(26*time.Hour + 12345*time.Millisecond)
			w.both(w.synced)
		}
		w.Must(w.synced())
		w.always()
		w.agree()
	}
	w.say("settle")
	settle()
	// Once a person decided everything, nothing differs.
	for range 20 {
		if len(w.conflicts()) == 0 {
			break
		}
		w.decide()
		w.Must(w.synced())
	}
	w.say("all decided")
	settle()
	for range 6 {
		w.remind()
		w.always()
	}
	if left := w.conflicts(); len(left) > 0 {
		w.failf("still open after deciding: %+v", left)
	}
}

// inherit notes the maker of records that have just come to be in the Hub.
func (w *series) inherit(who string) {
	w.T.Helper()
	rows, err := w.Pool.Query(ctx, `SELECT e.object_id::text FROM events e JOIN objects o ON o.id=e.object_id
		WHERE o.created_at=$1 AND e.master_id IS NULL`, w.Clock())
	w.Must(err)
	made, err := pgx.CollectRows(rows, pgx.RowTo[string])
	w.Must(err)
	for _, id := range made {
		if _, known := w.by[w.uid(id)]; !known {
			w.by[w.uid(id)] = who
		}
	}
}
