package calsync

// The exact times of what is written to the other side. The Hub counts whole
// minutes, the other side to the second, and it names an occurrence by its exact
// start. Every moment either writer puts down comes from here.

import (
	"slices"
	"strings"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/calendar/ical"
	"familyhub/internal/recur"
)

// said is one series or occurrence as the other side had it: as the Hub reads
// it, and its times to the second.
type said struct {
	spec     calendar.Spec
	from, to time.Time
}

// basis is what the other side said. It is empty where nothing is there yet.
type basis struct {
	series *said
	added  map[string]time.Time // the additional dates, by their keys
	parts  map[string]*said     // the changed occurrences
}

// timing gives the times that will hold once series is written over basis.
type timing struct {
	basis
	series   calendar.Spec
	from, to time.Time // of the series; zero for whole days
}

func newTiming(series calendar.Spec, b basis) (t timing, err error) {
	from, to, err := timing{basis: b, series: series}.span(series, b.series, time.Time{})
	return timing{basis: b, series: series, from: from, to: to}, err
}

// due is when the series has the occurrence at key: an additional date by its
// own RDATE, a new one on the whole minute; any other occurrence has the seconds
// of the start of the series.
func (t timing) due(key string) (time.Time, error) {
	if t.series.AllDay {
		return time.Time{}, nil
	}
	if at, ok := t.added[key]; ok {
		return at, nil
	}
	loc, err := time.LoadLocation(t.series.TZ)
	if err != nil {
		return time.Time{}, ErrUnsupported
	}
	day, clock, _ := strings.Cut(key, "T")
	date, err := recur.ParseDate(day)
	if err != nil {
		return time.Time{}, ErrUnsupported
	}
	at, err := recur.LocalTime(date, clock, loc)
	if err != nil {
		return time.Time{}, ErrUnsupported
	}
	if slices.Contains(t.series.RDates, key) {
		return at, nil
	}
	return at.Add(time.Duration(t.from.Second()) * time.Second), nil
}

// span is when s takes place. before is what the other side said of the same
// part, due when the series has it. A start and a length that stay keep their
// seconds; a length is added to the instant, also over a change of the clocks.
func (t timing) span(s calendar.Spec, before *said, due time.Time) (from, to time.Time, err error) {
	if s.AllDay {
		return from, to, nil
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return from, to, ErrUnsupported
	}
	if from, err = startOf(s, loc); err != nil {
		return from, to, ErrUnsupported
	}
	stayed := before != nil && sameStart(before.spec, s)
	switch {
	case stayed:
		from = before.from
	case due.Truncate(time.Minute).Equal(from):
		from = due
	}
	to = from.Add(time.Duration(s.Minutes) * time.Minute)
	switch {
	case stayed && (before.spec.Minutes == s.Minutes || t.lasted(before, s.Minutes)):
		to = before.to
	case !t.from.IsZero() && t.series.Minutes == s.Minutes:
		to = from.Add(t.to.Sub(t.from))
	}
	return from, to, nil
}

// lasted tells that the part was as long as its series, which the Hub says as
// minutes: the same length read at another second may count one less.
func (t timing) lasted(part *said, minutes int) bool {
	series := t.basis.series
	return series != nil && minutes == series.spec.Minutes && part.to.Sub(part.from) == series.to.Sub(series.from)
}

func sameStart(a, b calendar.Spec) bool {
	return a.AllDay == b.AllDay && a.Date == b.Date && a.Time == b.Time && a.TZ == b.TZ && a.Later == b.Later
}

// exactly reads the instant of one value to the second.
func (r reading) exactly(p ical.Prop, value string) (time.Time, error) {
	m, err := r.time(p, value)
	if err != nil || m.clock == "" || m.odd {
		return m.at, err // whole days; an odd zone was read with its seconds
	}
	sec, err := time.Parse("05", value[len(icsTime)-2:len(icsTime)])
	return m.at.Add(time.Duration(sec.Second()) * time.Second), err
}

// said reads one VEVENT with its exact times.
func (r reading) said(c *ical.Component) (*said, bool) {
	s, _, err := r.spec(c)
	if err != nil {
		return nil, false
	}
	out := &said{spec: s}
	p, _ := c.Get("DTSTART")
	if out.from, err = r.exactly(p, p.Value); err != nil {
		return nil, false
	}
	out.to = out.from
	if end, ok := c.Get("DTEND"); ok {
		if out.to, err = r.exactly(end, end.Value); err != nil {
			return nil, false
		}
	} else if d, ok := c.Get("DURATION"); ok {
		length, ok := parseDuration(d.Value)
		if !ok {
			return nil, false
		}
		out.to = out.from.Add(length)
	}
	return out, true
}

// added are the additional dates of a series, by their keys in it.
func (r reading) added(master *ical.Component, series calendar.Spec) map[string]time.Time {
	out := map[string]time.Time{}
	for _, p := range master.Props {
		if p.Name != "RDATE" {
			continue
		}
		for v := range strings.SplitSeq(p.Value, ",") {
			m, err := r.time(p, v)
			if err != nil || m.clock == "" {
				continue
			}
			if at, err := r.exactly(p, v); err == nil {
				out[key(m, series)] = at
			}
		}
	}
	return out
}

// moments writes instants in the zone. The second reading of a repeated hour
// can only be said in UTC, so it gets a property of its own.
func moments(name, tz string, at ...time.Time) ([]ical.Prop, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, ErrUnsupported
	}
	var local, utc []string
	for _, t := range at {
		if tz == "UTC" || secondOfTwo(t.Truncate(time.Minute), loc) {
			utc = append(utc, t.UTC().Format(icsTime)+"Z")
		} else {
			local = append(local, t.In(loc).Format(icsTime))
		}
	}
	var out []ical.Prop
	if len(local) > 0 {
		out = append(out, ical.Prop{Name: name, Value: strings.Join(local, ","), Params: []ical.Param{{Name: "TZID", Values: []string{tz}}}})
	}
	if len(utc) > 0 {
		out = append(out, ical.Prop{Name: name, Value: strings.Join(utc, ",")})
	}
	return out, nil
}

// dates writes the EXDATE or RDATE of the series.
func (t timing) dates(name string, keys []string) ([]ical.Prop, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	if t.series.AllDay {
		p, err := timeProp(name, true, t.series.TZ, keys...)
		return []ical.Prop{p}, err
	}
	at := make([]time.Time, len(keys))
	for i, k := range keys {
		var err error
		if at[i], err = t.due(k); err != nil {
			return nil, err
		}
	}
	return moments(name, t.series.TZ, at...)
}
