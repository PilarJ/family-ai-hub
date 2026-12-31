// Package recur computes recurring household tasks and calendar series.
// It is pure: no I/O, no clock and no dependence on the machine's zone.
package recur

import (
	"cmp"
	"fmt"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

func invalid(format string, args ...any) error {
	return domain.ErrInvalid.WithMessage(fmt.Sprintf(i18n.T(format), args...))
}

// Date is a calendar day without a zone.
type Date struct {
	Year  int
	Month time.Month
	Day   int
}

// ParseDate reads "2026-04-01".
func ParseDate(s string) (Date, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return Date{}, invalid("Datum musí mít tvar RRRR-MM-DD a existovat v kalendáři.")
	}
	return dateOfUTC(t), nil
}

// DateOf is the calendar day of an instant in a zone.
func DateOf(t time.Time, loc *time.Location) Date {
	y, m, d := t.In(loc).Date()
	return Date{y, m, d}
}

func dateOfUTC(t time.Time) Date { return DateOf(t, time.UTC) }

// utc is the day as a zoneless value; calendar arithmetic happens here so
// that DST can never shift a date.
func (d Date) utc() time.Time {
	return time.Date(d.Year, d.Month, d.Day, 0, 0, 0, 0, time.UTC)
}

func (d Date) String() string {
	return fmt.Sprintf("%04d-%02d-%02d", d.Year, int(d.Month), d.Day)
}

func (d Date) IsZero() bool { return d == Date{} }

func (d Date) Compare(o Date) int {
	return cmp.Or(cmp.Compare(d.Year, o.Year), cmp.Compare(d.Month, o.Month), cmp.Compare(d.Day, o.Day))
}

func (d Date) Before(o Date) bool { return d.Compare(o) < 0 }

func (d Date) After(o Date) bool { return d.Compare(o) > 0 }

func (d Date) AddDays(n int) Date { return dateOfUTC(d.utc().AddDate(0, 0, n)) }

func (d Date) Weekday() time.Weekday { return d.utc().Weekday() }

// In returns the start of the day in loc. Where midnight does not exist it is
// the first moment after the gap.
func (d Date) In(loc *time.Location) time.Time { return resolve(d, 0, 0, loc) }

// MarshalText makes Date a JSON string; the zero date is "".
func (d Date) MarshalText() ([]byte, error) {
	if d.IsZero() {
		return []byte{}, nil
	}
	return []byte(d.String()), nil
}

func (d *Date) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*d = Date{}
		return nil
	}
	v, err := ParseDate(string(b))
	if err != nil {
		return err
	}
	*d = v
	return nil
}

// LocalTime resolves a wall clock time: a nonexistent time moves forward by
// the length of the gap, an ambiguous one is the first.
func LocalTime(d Date, hhmm string, loc *time.Location) (time.Time, error) {
	h, m, err := parseClock(hhmm)
	if err != nil {
		return time.Time{}, err
	}
	return resolve(d, h, m, loc), nil
}

func parseClock(s string) (int, int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil || len(s) != 5 {
		return 0, 0, invalid("Čas musí mít tvar HH:MM.")
	}
	return t.Hour(), t.Minute(), nil
}

// SecondReading is the later of the two instants a wall clock time names when
// clocks go back; ok is false when the time is read only once.
func SecondReading(d Date, hhmm string, loc *time.Location) (time.Time, bool) {
	h, m, err := parseClock(hhmm)
	if err != nil {
		return time.Time{}, false
	}
	first := resolve(d, h, m, loc)
	_, before := first.Add(-24 * time.Hour).Zone()
	_, after := first.Add(24 * time.Hour).Zone()
	second := first.Add(time.Duration(before-after) * time.Second)
	if before <= after || second.Format("2006-01-02 15:04") != d.String()+" "+hhmm {
		return time.Time{}, false
	}
	return second, true
}

// resolve is explicit because time.Date does not promise which side of a
// transition it picks.
func resolve(d Date, hour, minute int, loc *time.Location) time.Time {
	wall := d.utc().Add(time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute)
	offset := func(t time.Time) time.Duration {
		_, sec := t.In(loc).Zone()
		return time.Duration(sec) * time.Second
	}
	// Two days on either side straddle any single transition, even a skipped day.
	before := offset(wall.Add(-48 * time.Hour))
	after := offset(wall.Add(48 * time.Hour))
	early, late := wall.Add(-before), wall.Add(-after)
	if offset(early) != before && offset(late) == after {
		return late.In(loc)
	}
	// The ordinary case, the first of two readings, or a gap: in a gap the old
	// offset lands exactly its length later.
	return early.In(loc)
}
