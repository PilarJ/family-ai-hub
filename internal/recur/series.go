package recur

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// maxOccurrences bounds one Between call.
const maxOccurrences = 10000

// Series is a start plus a rule plus exceptions.
type Series struct {
	Start Date   `json:"start"`
	Time  string `json:"time,omitempty"` // "HH:MM" local, empty = all-day
	TZ    string `json:"tz"`             // IANA
	Rule  *Rule  `json:"rule,omitempty"` // nil = single occurrence
	// StartCounts makes Start an occurrence even if the rule does not match it,
	// as RFC 5545 requires of DTSTART. Set it for imported series.
	StartCounts bool     `json:"start_counts,omitempty"`
	ExDates     []string `json:"exdates,omitempty"` // occurrence keys removed
	RDates      []string `json:"rdates,omitempty"`  // extra occurrence keys
}

// Occurrence is one instance of a series.
type Occurrence struct {
	// Key is the stable identity: the original local "2026-04-01" or
	// "2026-04-01T22:00". DST never changes it.
	Key    string
	Date   Date
	At     time.Time // UTC; local midnight for all-day
	AllDay bool
}

func compareOcc(a, b Occurrence) int {
	return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Key, b.Key))
}

// compiled is a validated series.
type compiled struct {
	Series
	loc    *time.Location
	hour   int
	minute int
}

func (s Series) compile() (compiled, error) {
	c := compiled{Series: s}
	if _, err := ParseDate(s.Start.String()); err != nil {
		return c, invalid("Série nemá platné datum začátku.")
	}
	// "" and "Local" would silently mean UTC or the server's own zone.
	if s.TZ == "" || s.TZ == "Local" {
		return c, invalid("Chybí časová zóna, například Europe/Prague.")
	}
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return c, invalid("Neznámá časová zóna. Použijte název jako Europe/Prague.")
	}
	c.loc = loc
	if s.Time != "" {
		if c.hour, c.minute, err = parseClock(s.Time); err != nil {
			return c, err
		}
	}
	if s.Rule != nil {
		if err := s.Rule.Validate(); err != nil {
			return c, err
		}
	}
	for _, k := range s.ExDates {
		if _, err := c.parseKey(k); err != nil {
			return c, err
		}
	}
	return c, nil
}

func (c compiled) at(d Date) Occurrence {
	o := Occurrence{Key: d.String(), Date: d, AllDay: c.Time == ""}
	if !o.AllDay {
		o.Key += "T" + c.Time
	}
	o.At = resolve(d, c.hour, c.minute, c.loc).UTC()
	return o
}

// parseKey turns a key of this series back into its occurrence.
func (c compiled) parseKey(key string) (Occurrence, error) {
	date, clock, timed := strings.Cut(key, "T")
	d, err := ParseDate(date)
	if err != nil || timed != (c.Time != "") {
		return Occurrence{}, invalid("Klíč výskytu neodpovídá sérii (celodenní RRRR-MM-DD, jinak RRRR-MM-DDTHH:MM).")
	}
	var h, m int
	if timed {
		if h, m, err = parseClock(clock); err != nil {
			return Occurrence{}, err
		}
	}
	return Occurrence{Key: key, Date: d, At: resolve(d, h, m, c.loc).UTC(), AllDay: !timed}, nil
}

// ruleEach yields, in order, what the start and the rule produce, before any
// exceptions. A non-zero since lets it skip periods that end before it.
func (c compiled) ruleEach(since time.Time, yield func(Occurrence) bool) {
	if c.Rule == nil {
		yield(c.at(c.Start))
		return
	}
	r := *c.Rule
	cur := newCursor(r, c.Start)
	emitted := 0
	emit := func(o Occurrence) bool {
		emitted++
		return yield(o) && (r.Count == 0 || emitted < r.Count)
	}
	if c.StartCounts && !emit(c.at(c.Start)) {
		return
	}
	k := 0
	// COUNT is counted from the start, so a counted series cannot skip.
	if r.Count == 0 && !since.IsZero() {
		if d := DateOf(since, c.loc).AddDays(-2); d.After(c.Start) {
			k = cur.seek(d)
		}
	}
	for empty := 0; empty <= cur.cycle(); k++ {
		p := cur.period(k)
		if p.Year > 9999 || r.Until != nil && p.After(*r.Until) {
			return
		}
		dates := cur.dates(p)
		if len(dates) == 0 {
			empty++
			continue
		}
		empty = 0
		for _, d := range dates {
			if d.Before(c.Start) || c.StartCounts && d == c.Start {
				continue
			}
			o := c.at(d)
			if r.Until != nil && d.After(*r.Until) || r.UntilAt != nil && o.At.After(*r.UntilAt) {
				return
			}
			if !emit(o) {
				return
			}
		}
	}
}

// each merges the rule with RDates and drops ExDates.
func (c compiled) each(since time.Time, yield func(Occurrence) bool) error {
	extra := make([]Occurrence, 0, len(c.RDates))
	for _, k := range c.RDates {
		o, err := c.parseKey(k)
		if err != nil {
			return err
		}
		extra = append(extra, o)
	}
	slices.SortFunc(extra, compareOcc)
	extra = slices.Compact(extra)
	excluded := make(map[string]bool, len(c.ExDates))
	for _, k := range c.ExDates {
		excluded[k] = true
	}
	more := true
	send := func(o Occurrence) bool {
		if !excluded[o.Key] {
			more = yield(o)
		}
		return more
	}
	c.ruleEach(since, func(o Occurrence) bool {
		for len(extra) > 0 && compareOcc(extra[0], o) <= 0 {
			e := extra[0]
			extra = extra[1:]
			if e.Key != o.Key && !send(e) {
				return false
			}
		}
		return send(o)
	})
	for _, e := range extra {
		if !more || !send(e) {
			break
		}
	}
	return nil
}

// Between returns the occurrences with At in [from, to), sorted, at most max
// of them (10000 if max is not positive or larger). An all-day occurrence is
// placed at its local midnight.
func (s Series) Between(from, to time.Time, max int) ([]Occurrence, error) {
	out, _, err := s.Unfold(from, to, max, nil)
	return out, err
}

// Unfold is Between that also says whether the list is whole: false when the
// range has more occurrences than were returned. Only those keep accepts are
// returned and counted; nil accepts all.
func (s Series) Unfold(from, to time.Time, max int, keep func(Occurrence) bool) (out []Occurrence, whole bool, err error) {
	c, err := s.compile()
	if err != nil {
		return nil, false, err
	}
	if max <= 0 || max > maxOccurrences {
		max = maxOccurrences
	}
	whole = true
	err = c.each(from, func(o Occurrence) bool {
		if !o.At.Before(to) {
			return false
		}
		if !o.At.Before(from) && (keep == nil || keep(o)) {
			if len(out) == max {
				whole = false
				return false
			}
			out = append(out, o)
		}
		return true
	})
	return out, whole, err
}

// Next returns the first occurrence strictly after the instant.
func (s Series) Next(after time.Time) (Occurrence, bool, error) {
	c, err := s.compile()
	if err != nil {
		return Occurrence{}, false, err
	}
	return c.first(after, func(o Occurrence) bool { return o.At.After(after) })
}

// NextAfterKey returns the occurrence following the one with this key, which
// may itself have been excluded meanwhile.
func (s Series) NextAfterKey(key string) (Occurrence, bool, error) {
	c, err := s.compile()
	if err != nil {
		return Occurrence{}, false, err
	}
	ref, err := c.parseKey(key)
	if err != nil {
		return Occurrence{}, false, err
	}
	return c.first(ref.At, func(o Occurrence) bool { return compareOcc(o, ref) > 0 })
}

func (c compiled) first(since time.Time, match func(Occurrence) bool) (found Occurrence, ok bool, err error) {
	err = c.each(since, func(o Occurrence) bool {
		if match(o) {
			found, ok = o, true
		}
		return !ok
	})
	return found, ok, err
}

// SplitAt cuts the series for "this and future": before ends just ahead of
// key, after begins with it. COUNT and exceptions are divided between them.
// When key is the first occurrence, before is empty.
func (s Series) SplitAt(key string) (before, after Series, err error) {
	c, err := s.compile()
	if err != nil {
		return Series{}, Series{}, err
	}
	split, err := c.parseKey(key)
	if err != nil {
		return Series{}, Series{}, err
	}

	// The rule's own occurrences around the cut, exceptions ignored.
	var last, next *Occurrence
	n := 0
	c.ruleEach(time.Time{}, func(o Occurrence) bool {
		if compareOcc(o, split) < 0 {
			last, n = &o, n+1
			return true
		}
		next = &o
		return false
	})
	if !(next != nil && next.Key == key) && !slices.Contains(s.RDates, key) {
		return Series{}, Series{}, invalid("Série takový výskyt nemá.")
	}

	before, after = s.clone(), s.clone()
	divide := func(keys []string) (lo, hi []string) {
		for _, k := range keys {
			if o, err := c.parseKey(k); err == nil && compareOcc(o, split) < 0 {
				lo = append(lo, k)
			} else {
				hi = append(hi, k)
			}
		}
		return lo, hi
	}
	before.ExDates, after.ExDates = divide(s.ExDates)
	before.RDates, after.RDates = divide(s.RDates)

	switch {
	case before.Rule == nil && last != nil:
		// The single start stays in before as it is.
	case last == nil:
		// Nothing of the rule remains: an end before the start says so, since
		// a zero Count would mean "endless".
		if before.Rule == nil {
			before.Rule = &Rule{Freq: "daily"}
		}
		end := s.Start.AddDays(-1)
		before.Rule.Until, before.Rule.UntilAt, before.Rule.Count = &end, nil, 0
		before.StartCounts = false
	case before.Rule.Count > 0:
		before.Rule.Count = n
	default:
		end := last.Date
		before.Rule.Until, before.Rule.UntilAt = &end, nil
	}

	switch {
	case next == nil:
		// Only extra dates are left; the one at the cut becomes the start.
		after.Start, after.Rule, after.StartCounts = split.Date, nil, false
		if _, clock, timed := strings.Cut(key, "T"); timed {
			after.Time = clock
		}
		after.RDates = slices.DeleteFunc(after.RDates, func(k string) bool { return k == key })
	case last != nil:
		// next is in a period aligned with the old start, so the interval
		// keeps its phase.
		after.Start, after.StartCounts = next.Date, false
		if after.Rule != nil && after.Rule.Count > 0 {
			after.Rule.Count -= n
		}
	}
	return before, after, nil
}

// clone copies what SplitAt changes, so the original stays intact.
func (s Series) clone() Series {
	if s.Rule != nil {
		r := *s.Rule
		s.Rule = &r
	}
	s.ExDates = slices.Clone(s.ExDates)
	s.RDates = slices.Clone(s.RDates)
	return s
}
