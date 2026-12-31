package calsync

// Between iCalendar and the Hub's form of an event.

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/calendar/ical"
	"familyhub/internal/recur"
)

const (
	icsDate = "20060102"
	icsTime = "20060102T150405"
)

type moment struct {
	date  recur.Date
	clock string // "" = whole day
	at    time.Time
	loc   *time.Location
	odd   bool // the zone could not be taken over
}

// zoneByName resolves a TZID, also the long forms some programs write.
func zoneByName(name string) (*time.Location, bool) {
	parts := strings.Split(strings.Trim(name, "/"), "/")
	for i := range parts {
		n := strings.Join(parts[i:], "/")
		if n == "" || n == "Local" {
			continue
		}
		if loc, err := time.LoadLocation(n); err == nil {
			return loc, true
		}
	}
	return nil, false
}

func offset(s string) (int, bool) {
	if len(s) < 5 || (s[0] != '+' && s[0] != '-') {
		return 0, false
	}
	h, err1 := strconv.Atoi(s[1:3])
	m, err2 := strconv.Atoi(s[3:5])
	if err1 != nil || err2 != nil {
		return 0, false
	}
	sec := h*3600 + m*60
	if s[0] == '-' {
		sec = -sec
	}
	return sec, true
}

// reading carries what one calendar says about time.
type reading struct {
	household *time.Location
	zones     map[string]int // offset of the standard time of a VTIMEZONE
}

func newReading(root *ical.Component, household *time.Location) reading {
	r := reading{household: household, zones: map[string]int{}}
	for _, c := range root.Children {
		if c.Name != "VTIMEZONE" {
			continue
		}
		for _, part := range c.Children {
			p, _ := part.Get("TZOFFSETTO")
			if sec, ok := offset(p.Value); ok {
				if _, have := r.zones[c.Text("TZID")]; !have || part.Name == "STANDARD" {
					r.zones[c.Text("TZID")] = sec
				}
			}
		}
	}
	return r
}

// time reads one DATE or DATE-TIME value of the property.
func (r reading) time(p ical.Prop, value string) (moment, error) {
	if len(value) == 8 {
		t, err := time.Parse(icsDate, value)
		return moment{date: recur.DateOf(t, time.UTC), loc: r.household}, err
	}
	plain, utc := strings.CutSuffix(value, "Z")
	t, err := time.Parse(icsTime, plain)
	if err != nil {
		return moment{}, err
	}
	m := moment{loc: r.household}
	name := p.Param("TZID")
	switch {
	case utc:
		m.loc = time.UTC
	case name == "":
	default:
		loc, ok := zoneByName(name)
		if ok {
			m.loc = loc
			break
		}
		sec, ok := r.zones[name]
		if !ok {
			return moment{}, fmt.Errorf("unknown zone")
		}
		at := time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.FixedZone("", sec))
		t = at.In(r.household)
		m.odd = true
	}
	m.date = recur.Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}
	m.clock = t.Format("15:04")
	if m.odd {
		m.at = t // the instant is known, also in a repeated hour
		return m, nil
	}
	m.at, err = recur.LocalTime(m.date, m.clock, m.loc)
	return m, err
}

// key is the identity of an occurrence in the zone of the series.
func key(m moment, s calendar.Spec) string {
	if s.AllDay || m.clock == "" {
		return m.date.String()
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		loc = m.loc
	}
	t := m.at.In(loc)
	return t.Format("2006-01-02T15:04")
}

func parseDuration(s string) (time.Duration, bool) {
	s = strings.TrimPrefix(s, "+")
	rest, ok := strings.CutPrefix(s, "P")
	if !ok {
		return 0, false
	}
	var out time.Duration
	units := map[byte]time.Duration{'W': 7 * 24 * time.Hour, 'D': 24 * time.Hour, 'H': time.Hour, 'M': time.Minute, 'S': time.Second}
	n := 0
	for i := 0; i < len(rest); i++ {
		switch c := rest[i]; {
		case c >= '0' && c <= '9':
			n = n*10 + int(c-'0')
			if n > 1_000_000 {
				return 0, false
			}
		case c == 'T':
		case units[c] != 0:
			out, n = out+time.Duration(n)*units[c], 0
		default:
			return 0, false
		}
	}
	return out, true
}

// spec reads one VEVENT without its repetition.
func (r reading) spec(ev *ical.Component) (s calendar.Spec, locked bool, err error) {
	s = calendar.Spec{Title: ev.Text("SUMMARY"), Place: ev.Text("LOCATION"), Note: ev.Text("DESCRIPTION"),
		Cancelled: strings.EqualFold(ev.Text("STATUS"), "CANCELLED")}
	p, ok := ev.Get("DTSTART")
	if !ok {
		return s, false, fmt.Errorf("no start")
	}
	start, err := r.time(p, p.Value)
	if err != nil {
		return s, false, err
	}
	s.Date, s.Time, s.TZ, s.AllDay, s.Days, locked = start.date, start.clock, start.loc.String(), start.clock == "", 1, start.odd
	// An instant written in UTC may name its zone (see vevent); one from a
	// zone the Hub lacks may fall into a repeated hour. Both keep the instant.
	if !s.AllDay {
		if name := ev.Text(zoneProp); name != "" && start.loc == time.UTC {
			if loc, ok := zoneByName(name); ok {
				s.SetStart(start.at, loc)
			}
		} else if start.odd {
			s.SetStart(start.at, start.loc)
		}
	}
	end, hasEnd := ev.Get("DTEND")
	duration, hasDuration := ev.Get("DURATION")
	switch {
	case hasEnd:
		to, err := r.time(end, end.Value)
		if err != nil {
			return s, false, err
		}
		if s.AllDay {
			s.Days = 0
			for d := s.Date; d.Before(to.date) && s.Days < 400; d = d.AddDays(1) {
				s.Days++
			}
			s.Days = max(s.Days, 1)
		} else {
			s.Minutes = max(int(to.at.Sub(start.at)/time.Minute), 0)
		}
	case hasDuration:
		d, ok := parseDuration(duration.Value)
		if !ok {
			return s, false, fmt.Errorf("bad duration")
		}
		if s.AllDay {
			s.Days = max(int(d/(24*time.Hour)), 1)
		} else {
			s.Minutes = int(d / time.Minute)
		}
	}
	if s.Days > 366 || s.Minutes > 31*24*60 {
		s.Days, s.Minutes, locked = min(s.Days, 366), min(s.Minutes, 31*24*60), true
	}
	return s, locked, nil
}

// resources splits a calendar into its series by UID.
func resources(root *ical.Component, household *time.Location) map[string]calendar.Resource {
	r := newReading(root, household)
	events := map[string][]*ical.Component{}
	for _, c := range root.Children {
		if c.Name == "VEVENT" && c.Text("UID") != "" {
			events[c.Text("UID")] = append(events[c.Text("UID")], c)
		}
	}
	out := map[string]calendar.Resource{}
	for uid, list := range events {
		if res, err := r.resource(list); err == nil {
			res.UID = uid
			out[uid] = res
		}
	}
	return out
}

func (r reading) resource(list []*ical.Component) (res calendar.Resource, err error) {
	i := slices.IndexFunc(list, func(c *ical.Component) bool { _, ok := c.Get("RECURRENCE-ID"); return !ok })
	if i < 0 {
		// Only single occurrences were shared with us: each is its own event.
		i = 0
		res.Locked = true
	}
	master := list[i]
	var locked bool
	if res.Master, locked, err = r.spec(master); err != nil {
		return res, err
	}
	res.Locked = res.Locked || locked
	s := &res.Master
	if rule, ok := master.Get("RRULE"); ok {
		loc, _ := zoneByName(s.TZ)
		if s.AllDay || loc == nil {
			loc = r.household
		}
		parsed, err := recur.ParseRRULE(rule.Value, loc)
		if err != nil {
			res.Locked = true // shown once, never written back
		} else {
			s.Rule, s.StartCounts = &parsed, true
		}
	}
	dates := func(name string) []string {
		var out []string
		for _, p := range master.Props {
			if p.Name != name {
				continue
			}
			for _, v := range strings.Split(p.Value, ",") {
				m, err := r.time(p, v)
				if err != nil {
					res.Locked = true
					continue
				}
				out = append(out, key(m, *s))
			}
		}
		return out
	}
	s.ExDates, s.RDates = dates("EXDATE"), dates("RDATE")
	for j, c := range list {
		p, ok := c.Get("RECURRENCE-ID")
		if j == i || !ok {
			continue
		}
		at, err := r.time(p, p.Value)
		if err != nil || p.Param("RANGE") != "" {
			res.Locked = true
			continue
		}
		k := key(at, *s)
		o, locked, err := r.spec(c)
		if err != nil {
			res.Locked = true
			continue
		}
		res.Locked = res.Locked || locked
		if o.Cancelled {
			s.ExDates = append(s.ExDates, k)
			continue
		}
		if res.Overrides == nil {
			res.Overrides = map[string]calendar.Spec{}
		}
		res.Overrides[k] = o
	}
	return res, nil
}

// --- writing

// timeProp writes a local moment in the zone of the event.
func timeProp(name string, allDay bool, tz string, keys ...string) (ical.Prop, error) {
	p := ical.Prop{Name: name}
	values := make([]string, len(keys))
	for i, k := range keys {
		day, clock, timed := strings.Cut(k, "T")
		d, err := recur.ParseDate(day)
		if err != nil {
			return p, err
		}
		values[i] = strings.ReplaceAll(d.String(), "-", "")
		if timed {
			values[i] += "T" + strings.ReplaceAll(clock, ":", "") + "00"
			if tz == "UTC" {
				values[i] += "Z"
			}
		}
	}
	switch {
	case allDay:
		p.Params = []ical.Param{{Name: "VALUE", Values: []string{"DATE"}}}
	case tz != "UTC":
		p.Params = []ical.Param{{Name: "TZID", Values: []string{tz}}}
	}
	p.Value = strings.Join(values, ",")
	return p, nil
}

var known = []string{"UID", "DTSTAMP", "DTSTART", "DTEND", "DURATION", "SUMMARY", "LOCATION", "DESCRIPTION", "RRULE", "EXDATE", "RDATE",
	"RECURRENCE-ID", "STATUS", "SEQUENCE", "LAST-MODIFIED", zoneProp}

// zoneProp keeps the zone of an event whose start had to be written in UTC.
const zoneProp = "X-FAMILYHUB-TZID"

const keyTime = "2006-01-02T15:04"

// startOf is the instant a timed event starts.
func startOf(s calendar.Spec, loc *time.Location) (time.Time, error) {
	if s.Later && s.Rule == nil {
		if at, ok := recur.SecondReading(s.Date, s.Time, loc); ok {
			return at, nil
		}
	}
	return recur.LocalTime(s.Date, s.Time, loc)
}

// secondOfTwo tells that the local term of the instant would be read as an
// earlier one: a TZID cannot say the second reading of a repeated hour.
func secondOfTwo(at time.Time, loc *time.Location) bool {
	second, ok := recur.SecondReading(recur.DateOf(at, loc), at.In(loc).Format("15:04"), loc)
	return ok && at.Equal(second)
}

// vevent writes the series, or with a key one of its changed occurrences.
func vevent(uid string, s calendar.Spec, recurrence string, t timing, base *ical.Component, now time.Time) (*ical.Component, error) {
	c := &ical.Component{Name: "VEVENT"}
	c.Add("UID", ical.Escape(uid))
	c.Add("DTSTAMP", now.UTC().Format(icsTime)+"Z")
	c.Add("LAST-MODIFIED", now.UTC().Format(icsTime)+"Z")
	add := func(props []ical.Prop, err error) error {
		c.Props = append(c.Props, props...)
		return err
	}
	one := func(name, tz string, at time.Time) error { return add(moments(name, tz, at)) }
	var due time.Time
	var err error
	from, to := t.from, t.to
	if recurrence != "" {
		if due, err = t.due(recurrence); err == nil {
			from, to, err = t.span(s, t.parts[recurrence], due)
		}
		if err != nil {
			return nil, err
		}
	}
	switch {
	case s.AllDay:
		for name, day := range map[string]recur.Date{"DTSTART": s.Date, "DTEND": s.Date.AddDays(max(s.Days, 1))} {
			p, err := timeProp(name, true, s.TZ, day.String())
			if err := add([]ical.Prop{p}, err); err != nil {
				return nil, err
			}
		}
	default:
		loc, err := time.LoadLocation(s.TZ)
		if err != nil {
			return nil, ErrUnsupported
		}
		if s.Rule != nil {
			// A repetition counts from the series' own local time, also one the
			// clocks skip or repeat; only the seconds are those of the instant.
			p, err := timeProp("DTSTART", false, s.TZ, calendar.OccurrenceKey(s.Date, s.Time))
			if err != nil {
				return nil, err
			}
			p.Value = p.Value[:len(icsTime)-2] + from.UTC().Format("05") + p.Value[len(icsTime):]
			c.Props = append(c.Props, p)
		} else {
			if secondOfTwo(from.Truncate(time.Minute), loc) {
				c.Add(zoneProp, s.TZ)
			}
			if err := one("DTSTART", s.TZ, from); err != nil {
				return nil, err
			}
		}
		if err := one("DTEND", s.TZ, to); err != nil {
			return nil, err
		}
	}
	switch {
	case recurrence == "":
	case t.series.AllDay:
		p, err := timeProp("RECURRENCE-ID", true, t.series.TZ, recurrence)
		if err := add([]ical.Prop{p}, err); err != nil {
			return nil, err
		}
	default:
		if err := one("RECURRENCE-ID", t.series.TZ, due); err != nil {
			return nil, err
		}
	}
	for _, f := range []struct{ name, value string }{{"SUMMARY", s.Title}, {"LOCATION", s.Place}, {"DESCRIPTION", s.Note}} {
		if f.value != "" {
			c.Add(f.name, ical.Escape(f.value))
		}
	}
	if recurrence == "" && s.Rule != nil {
		rule, err := s.Series().RRULE()
		if err != nil {
			return nil, ErrUnsupported
		}
		c.Add("RRULE", rule)
	}
	if recurrence == "" {
		if err := add(t.dates("EXDATE", s.ExDates)); err != nil {
			return nil, err
		}
		if err := add(t.dates("RDATE", s.RDates)); err != nil {
			return nil, err
		}
	}
	if base != nil {
		keepTimes(c, base, s)
		seq, _ := strconv.Atoi(base.Text("SEQUENCE"))
		c.Add("SEQUENCE", strconv.Itoa(seq+1))
		c.Props = append(c.Props, base.Without(known...)...)
		c.Children = base.Children // alarms and the like stay
	}
	return c, nil
}

// keepTimes puts back the start and end of base in the form it had them, where
// the Hub's say the same. A zone base defines under its own name is not kept,
// its definition is not written any more.
func keepTimes(c, base *ical.Component, s calendar.Spec) {
	before, _, err := newReading(base, time.UTC).spec(base)
	if err != nil || !sameTime(before, s) {
		return
	}
	times := []string{"DTSTART", "DTEND", "DURATION", zoneProp}
	var kept []ical.Prop
	for _, p := range base.Props {
		if slices.Contains(times, p.Name) {
			if tz := p.Param("TZID"); tz != "" && tz != s.TZ {
				return
			}
			kept = append(kept, p)
		}
	}
	c.Props = append(slices.DeleteFunc(c.Props, func(p ical.Prop) bool { return slices.Contains(times, p.Name) }), kept...)
}

// encode writes a resource as one calendar object. Everything of base that the
// Hub does not manage is kept.
func encode(res calendar.Resource, baseText string, now time.Time) ([]byte, error) {
	root := &ical.Component{Name: "VCALENDAR"}
	old := map[string]*ical.Component{}
	baseRoot := &ical.Component{}
	if baseText != "" {
		base, err := ical.Parse([]byte(baseText))
		if err != nil {
			return nil, ErrAnswer
		}
		root.Props, baseRoot = base.Props, base
		r := newReading(base, time.UTC)
		for _, c := range base.Children {
			switch c.Name {
			case "VEVENT":
				k := ""
				if p, ok := c.Get("RECURRENCE-ID"); ok {
					at, err := r.time(p, p.Value)
					if err != nil {
						continue
					}
					k = key(at, res.Master)
				}
				old[k] = c
			case "VTIMEZONE":
			default:
				root.Children = append(root.Children, c)
			}
		}
	} else {
		root.Add("VERSION", "2.0")
		root.Add("PRODID", "-//Family AI Hub//Calendar//CS")
	}
	// A floating time of base is read in the zone it will be written in.
	zone, err := time.LoadLocation(res.Master.TZ)
	if err != nil {
		return nil, ErrUnsupported
	}
	r := newReading(baseRoot, zone)
	var b basis
	if c := old[""]; c != nil {
		b.series, _ = r.said(c)
		b.added = r.added(c, res.Master)
	}
	b.parts = map[string]*said{}
	for k, c := range old {
		if k != "" {
			b.parts[k], _ = r.said(c)
		}
	}
	t, err := newTiming(res.Master, b)
	if err != nil {
		return nil, err
	}
	master, err := vevent(res.UID, res.Master, "", t, old[""], now)
	if err != nil {
		return nil, err
	}
	events := []*ical.Component{master}
	specs := []calendar.Spec{res.Master}
	for _, k := range slices.Sorted(maps.Keys(res.Overrides)) {
		c, err := vevent(res.UID, res.Overrides[k], k, t, old[k], now)
		if err != nil {
			return nil, err
		}
		events, specs = append(events, c), append(specs, res.Overrides[k])
	}
	seen := map[string]bool{"": true, "UTC": true}
	for _, s := range specs {
		if s.AllDay || seen[s.TZ] {
			continue
		}
		seen[s.TZ] = true
		loc, err := time.LoadLocation(s.TZ)
		if err != nil {
			return nil, ErrUnsupported
		}
		root.Children = append(root.Children, vtimezone(loc, s.Date.Year))
	}
	root.Children = append(root.Children, events...)
	return root.Encode(), nil
}

// vtimezone describes a zone by its rules of the given year: the transitions
// repeat yearly on the same weekday of their month.
func vtimezone(loc *time.Location, year int) *ical.Component {
	tz := &ical.Component{Name: "VTIMEZONE"}
	tz.Add("TZID", loc.String())
	form := func(sec int) string {
		sign := "+"
		if sec < 0 {
			sign, sec = "-", -sec
		}
		return fmt.Sprintf("%s%02d%02d", sign, sec/3600, sec/60%60)
	}
	part := func(name string, at time.Time, from, to int, abbr string, rule bool) {
		c := &ical.Component{Name: name}
		local := at.UTC().Add(time.Duration(from) * time.Second) // wall clock just before the change
		c.Add("DTSTART", local.Format(icsTime))
		c.Add("TZOFFSETFROM", form(from))
		c.Add("TZOFFSETTO", form(to))
		c.Add("TZNAME", abbr)
		if rule {
			n := strconv.Itoa((local.Day()-1)/7 + 1)
			if local.AddDate(0, 0, 7).Month() != local.Month() {
				n = "-1"
			}
			c.Add("RRULE", fmt.Sprintf("FREQ=YEARLY;BYMONTH=%d;BYDAY=%s%s", local.Month(), n, strings.ToUpper(local.Weekday().String()[:2])))
		}
		tz.Children = append(tz.Children, c)
	}
	t := time.Date(year, 1, 1, 0, 0, 0, 0, loc)
	for range 2 {
		_, end := t.ZoneBounds()
		if end.IsZero() || end.Year() > year {
			break
		}
		_, from := t.Zone()
		abbr, to := end.Zone()
		name := "STANDARD"
		if end.IsDST() {
			name = "DAYLIGHT"
		}
		part(name, end, from, to, abbr, true)
		t = end
	}
	if len(tz.Children) == 0 {
		abbr, sec := t.Zone()
		part("STANDARD", time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(sec)*time.Second), sec, sec, abbr, false)
	}
	return tz
}

// single reads the one resource of a calendar object.
func single(text []byte, household *time.Location) (calendar.Resource, bool) {
	root, err := ical.Parse(text)
	if err != nil {
		return calendar.Resource{}, false
	}
	for _, res := range resources(root, household) {
		return res, true
	}
	return calendar.Resource{}, false
}
