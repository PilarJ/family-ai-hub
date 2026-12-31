package calendar

import (
	"slices"
	"time"

	"familyhub/internal/recur"
)

// Spec is what an event says, apart from who it is for. It is also the neutral
// form in which events travel to and from other calendars.
type Spec struct {
	Title  string     `json:"title"`
	Place  string     `json:"place,omitempty"`
	Note   string     `json:"note,omitempty"`
	AllDay bool       `json:"all_day,omitempty"`
	Date   recur.Date `json:"date"`
	Time   string     `json:"time,omitempty"` // HH:MM in TZ
	TZ     string     `json:"tz"`
	// Later says that Time is the second of its two readings on the day clocks
	// go back. A series keeps the rule of local time, so it counts only for an
	// event that does not repeat and for a changed occurrence. SetStart sets it.
	Later       bool        `json:"later,omitempty"`
	Days        int         `json:"days,omitempty"`
	Minutes     int         `json:"minutes,omitempty"`
	Rule        *recur.Rule `json:"rule,omitempty"`
	StartCounts bool        `json:"start_counts,omitempty"`
	ExDates     []string    `json:"exdates,omitempty"`
	RDates      []string    `json:"rdates,omitempty"`
	Cancelled   bool        `json:"cancelled,omitempty"`
}

// SetStart puts the moment into Date, Time, TZ and Later.
func (s *Spec) SetStart(at time.Time, loc *time.Location) {
	local := at.In(loc)
	s.Date, s.Time, s.TZ = recur.DateOf(at, loc), local.Format("15:04"), loc.String()
	second, ok := recur.SecondReading(s.Date, s.Time, loc)
	s.Later = ok && at.Truncate(time.Minute).Equal(second)
}

// instant is the moment a local term of the event means.
func instant(d recur.Date, clock string, later bool, loc *time.Location) (time.Time, error) {
	if later {
		if at, ok := recur.SecondReading(d, clock, loc); ok {
			return at, nil
		}
	}
	return recur.LocalTime(d, clock, loc)
}

// has tells whether the rule or the extra dates still produce this key.
func (s Spec) has(key string, household *time.Location) bool {
	s.ExDates = nil
	_, ok := s.At(key, household)
	return ok
}

// Series of the event; an event that does not repeat is a series of one.
func (s Spec) Series() recur.Series {
	return recur.Series{Start: s.Date, Time: s.Time, TZ: s.TZ, Rule: s.Rule, StartCounts: s.StartCounts, ExDates: s.ExDates, RDates: s.RDates}
}

// Key of the first occurrence.
func (s Spec) Key() string { return OccurrenceKey(s.Date, s.Time) }

// OccurrenceKey is the identity of an occurrence: its original local term.
func OccurrenceKey(d recur.Date, clock string) string {
	if clock == "" {
		return d.String()
	}
	return d.String() + "T" + clock
}

// Occurrence is one time an event takes place.
type Occurrence struct {
	Key     string
	AllDay  bool
	Date    recur.Date // first local day
	Last    recur.Date // last local day, inclusive
	Start   time.Time  // UTC; local midnight of a whole day
	End     time.Time  // UTC, exclusive
	ownZone *time.Location
}

func (s Spec) occurrence(key string, d recur.Date, at time.Time, loc, household *time.Location) Occurrence {
	o := Occurrence{Key: key, AllDay: s.AllDay, Date: d, Last: d, ownZone: loc}
	if s.AllDay {
		o.Last = d.AddDays(max(s.Days, 1) - 1)
		o.Start, o.End = d.In(household).UTC(), o.Last.AddDays(1).In(household).UTC()
		return o
	}
	if s.Later && s.Rule == nil && key == s.Key() {
		if second, ok := recur.SecondReading(s.Date, s.Time, loc); ok {
			at = second
		}
	}
	o.Start, o.End = at.UTC(), at.UTC().Add(time.Duration(s.Minutes)*time.Minute)
	o.Date = recur.DateOf(o.Start, household)
	o.Last = o.Date
	if s.Minutes > 0 {
		o.Last = recur.DateOf(o.End.Add(-time.Second), household)
	}
	return o
}

// Window is a range of local days [From, To) of the household.
type Window struct {
	From, To recur.Date
	Loc      *time.Location
}

// Has tells whether the occurrence reaches into the window. Whole days compare
// as days, so that no zone can move a holiday.
func (w Window) Has(o Occurrence) bool {
	if o.AllDay {
		return o.Date.Before(w.To) && !o.Last.Before(w.From)
	}
	from, to := w.From.In(w.Loc), w.To.In(w.Loc)
	return o.Start.Before(to) && (o.End.After(from) || !o.Start.Before(from))
}

// Occurrences of the event in the window, without the keys in skip.
func (s Spec) Occurrences(w Window, skip []string) ([]Occurrence, error) {
	out, _, err := s.unfold(w, skip)
	return out, err
}

// unfold is Occurrences that says whether none were left out.
func (s Spec) unfold(w Window, skip []string) ([]Occurrence, bool, error) {
	loc, err := time.LoadLocation(s.TZ)
	if err != nil {
		return nil, false, err
	}
	// Margins cover the length of the event and any difference of zones.
	length := time.Duration(max(s.Days, 1))*24*time.Hour + time.Duration(s.Minutes)*time.Minute
	from, to := w.From.In(w.Loc).Add(-length-72*time.Hour), w.To.In(w.Loc).Add(72*time.Hour)
	// A rule gives one a day at most, so only very many extra terms reach the
	// bound of one unfolding.
	list, whole, err := s.Series().Unfold(from, to, int(to.Sub(from).Hours()/24)+2+len(s.RDates), func(r recur.Occurrence) bool {
		return w.Has(s.occurrence(r.Key, r.Date, r.At, loc, w.Loc)) && !slices.Contains(skip, r.Key)
	})
	if err != nil {
		return nil, false, err
	}
	out := make([]Occurrence, len(list))
	for i, r := range list {
		out[i] = s.occurrence(r.Key, r.Date, r.At, loc, w.Loc)
	}
	return out, whole, nil
}

// At returns the occurrence with this key, when the event has it.
func (s Spec) At(key string, household *time.Location) (Occurrence, bool) {
	if len(key) < 10 {
		return Occurrence{}, false
	}
	d, err := recur.ParseDate(key[:10])
	if err != nil {
		return Occurrence{}, false
	}
	list, err := s.Occurrences(Window{d.AddDays(-2), d.AddDays(3), household}, nil)
	if err != nil {
		return Occurrence{}, false
	}
	for _, o := range list {
		if o.Key == key {
			return o, true
		}
	}
	return Occurrence{}, false
}

// span is the coarse range of days the event can ever touch; to is nil for an
// endless series.
func (s Spec) span() (from recur.Date, to *recur.Date) {
	from = s.Date
	last := s.Date
	endless := false
	switch {
	case s.Rule == nil:
	case s.Rule.Until != nil:
		last = *s.Rule.Until
	default:
		endless = true
	}
	for _, k := range s.RDates {
		d, err := recur.ParseDate(k[:min(10, len(k))])
		if err != nil {
			continue
		}
		if d.Before(from) {
			from = d
		}
		if d.After(last) {
			last = d
		}
	}
	if endless {
		return from.AddDays(-2), nil
	}
	last = last.AddDays(max(s.Days, 1) + s.Minutes/1440 + 2)
	return from.AddDays(-2), &last
}
