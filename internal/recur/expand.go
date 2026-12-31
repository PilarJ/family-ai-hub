package recur

import (
	"slices"
	"time"
)

// cursor walks the periods (day, week, month or year) of a validated rule.
type cursor struct {
	r        Rule
	start    Date
	anchor   Date // first day of the period containing start
	interval int
	weekdays []weekday
}

func newCursor(r Rule, start Date) cursor {
	c := cursor{r: r, start: start, anchor: start, interval: max(r.Interval, 1)}
	switch r.Freq {
	case "weekly":
		c.anchor = start.AddDays(-int((start.Weekday() - r.weekStart() + 7) % 7))
	case "monthly":
		c.anchor = Date{start.Year, start.Month, 1}
	case "yearly":
		c.anchor = Date{start.Year, 1, 1}
	}
	for _, s := range r.Weekdays {
		w, _ := parseWeekday(s)
		c.weekdays = append(c.weekdays, w)
	}
	return c
}

// cycle is the number of periods after which the Gregorian calendar repeats.
// That many empty periods in a row prove the rule can never match again.
func (c cursor) cycle() int {
	switch c.r.Freq {
	case "daily":
		return 146097
	case "weekly":
		return 20871
	case "monthly":
		return 4800
	}
	return 400
}

func (c cursor) period(k int) Date {
	n := k * c.interval
	a := c.anchor
	switch c.r.Freq {
	case "daily":
		return a.AddDays(n)
	case "weekly":
		return a.AddDays(7 * n)
	case "monthly":
		return dateOfUTC(a.utc().AddDate(0, n, 0))
	}
	return Date{a.Year + n, 1, 1}
}

// seek returns a period index at or before the one containing d.
func (c cursor) seek(d Date) int {
	var n int
	switch c.r.Freq {
	case "daily":
		n = int((d.utc().Unix() - c.anchor.utc().Unix()) / 86400)
	case "weekly":
		n = int((d.utc().Unix() - c.anchor.utc().Unix()) / (7 * 86400))
	case "monthly":
		n = (d.Year-c.anchor.Year)*12 + int(d.Month-c.anchor.Month)
	default:
		n = d.Year - c.anchor.Year
	}
	return max(n/c.interval-1, 0)
}

func monthLen(y int, m time.Month) int {
	return time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func (c cursor) inMonths(m time.Month) bool {
	return len(c.r.Months) == 0 || slices.Contains(c.r.Months, int(m))
}

func (c cursor) onMonthDay(d Date) bool {
	if len(c.r.MonthDays) == 0 {
		return true
	}
	fromEnd := d.Day - monthLen(d.Year, d.Month) - 1
	return slices.Contains(c.r.MonthDays, d.Day) || slices.Contains(c.r.MonthDays, fromEnd)
}

// onWeekday matches d; ordinals count within the span [first, first+length).
func (c cursor) onWeekday(d Date, pos, length int) bool {
	if len(c.weekdays) == 0 {
		return true
	}
	wd := d.Weekday()
	return slices.ContainsFunc(c.weekdays, func(w weekday) bool {
		switch {
		case w.day != wd:
			return false
		case w.n > 0:
			return pos/7+1 == w.n
		case w.n < 0:
			return -((length-1-pos)/7 + 1) == w.n
		}
		return true
	})
}

// monthDates are the candidates of one month; fallback is the day of the
// month used when the rule selects no days at all.
func (c cursor) monthDates(y int, m time.Month, fallback int) []Date {
	var out []Date
	length := monthLen(y, m)
	for day := 1; day <= length; day++ {
		d := Date{y, m, day}
		if len(c.r.MonthDays) == 0 && len(c.weekdays) == 0 {
			if day == fallback {
				out = append(out, d)
			}
		} else if c.onMonthDay(d) && c.onWeekday(d, day-1, length) {
			out = append(out, d)
		}
	}
	return out
}

func (c cursor) yearDates(y int) []Date {
	var out []Date
	if len(c.r.YearDates) > 0 {
		for _, s := range c.r.YearDates {
			if m, d, ok := parseYearDate(s); ok && d <= monthLen(y, m) {
				out = append(out, Date{y, m, d})
			}
		}
		slices.SortFunc(out, Date.Compare)
		return slices.Compact(out)
	}
	if len(c.weekdays) > 0 && len(c.r.Months) == 0 {
		// Ordinals count within the year.
		first := Date{y, 1, 1}
		length := Date{y, 12, 31}.utc().YearDay()
		for i := range length {
			if d := first.AddDays(i); c.onMonthDay(d) && c.onWeekday(d, i, length) {
				out = append(out, d)
			}
		}
		return out
	}
	for m := time.January; m <= time.December; m++ {
		switch {
		case len(c.r.Months) > 0:
			if !c.inMonths(m) {
				continue
			}
		case len(c.r.MonthDays) == 0:
			if m != c.start.Month {
				continue
			}
		}
		out = append(out, c.monthDates(y, m, c.start.Day)...)
	}
	return out
}

// dates returns the sorted matches within the period beginning at p.
func (c cursor) dates(p Date) []Date {
	var out []Date
	switch c.r.Freq {
	case "daily":
		if c.inMonths(p.Month) && c.onMonthDay(p) && c.onWeekday(p, 0, 1) {
			out = []Date{p}
		}
	case "weekly":
		for i := range 7 {
			d := p.AddDays(i)
			if len(c.weekdays) == 0 && d.Weekday() != c.start.Weekday() {
				continue
			}
			if !c.inMonths(d.Month) || !c.onWeekday(d, 0, 1) {
				continue
			}
			if c.r.WeekParity != "" {
				_, week := d.utc().ISOWeek()
				if (week%2 == 0) != (c.r.WeekParity == "even") {
					continue
				}
			}
			out = append(out, d)
		}
	case "monthly":
		if c.inMonths(p.Month) {
			out = c.monthDates(p.Year, p.Month, c.start.Day)
		}
	default:
		out = c.yearDates(p.Year)
	}
	if len(c.r.SetPos) == 0 {
		return out
	}
	var picked []Date
	for _, pos := range c.r.SetPos {
		i := pos - 1
		if pos < 0 {
			i = len(out) + pos
		}
		if i >= 0 && i < len(out) {
			picked = append(picked, out[i])
		}
	}
	slices.SortFunc(picked, Date.Compare)
	return slices.Compact(picked)
}
