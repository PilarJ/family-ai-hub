package recur

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// English grammar differs too much from the Czech one to share its sentences, so
// a rule is described here on its own. The rule is already valid.

var englishOrdinals = [...]string{"first", "second", "third", "fourth", "fifth"}

// englishList joins "a, b and c".
func englishList(v []string) string {
	if len(v) < 2 {
		return strings.Join(v, "")
	}
	return strings.Join(v[:len(v)-1], ", ") + " and " + v[len(v)-1]
}

// nth writes 1st, 2nd, 3rd, 4th.
func nth(n int) string {
	suffix := "th"
	switch {
	case n%100 >= 11 && n%100 <= 13:
	case n%10 == 1:
		suffix = "st"
	case n%10 == 2:
		suffix = "nd"
	case n%10 == 3:
		suffix = "rd"
	}
	return strconv.Itoa(n) + suffix
}

// position names a place in a row; negative numbers count from the end.
func position(n int) string {
	switch {
	case n == -1:
		return "last"
	case n == -2:
		return "second to last"
	case n < 0:
		return nth(-n) + " from last"
	}
	return nth(n)
}

func englishCount(n int, unit string) string {
	if n != 1 {
		unit += "s"
	}
	return strconv.Itoa(n) + " " + unit
}

// englishWeekdays renders "the first Monday and the last Friday" or "Tuesday and Wednesday".
func englishWeekdays(codes []string) string {
	var list []weekday
	for _, s := range codes {
		if w, ok := parseWeekday(s); ok {
			list = append(list, w)
		}
	}
	// Weeks start on Monday.
	slices.SortStableFunc(list, func(a, b weekday) int {
		if a.n != 0 || b.n != 0 {
			return 0
		}
		return int((a.day+6)%7) - int((b.day+6)%7)
	})
	var out []string
	for _, w := range list {
		switch {
		case w.n == 0:
			out = append(out, w.day.String())
		case w.n >= 1 && w.n <= 5:
			out = append(out, "the "+englishOrdinals[w.n-1]+" "+w.day.String())
		default:
			out = append(out, "the "+position(w.n)+" "+w.day.String())
		}
	}
	return englishList(out)
}

func englishMonths(months []int) string {
	var out []string
	for _, m := range sorted(months) {
		out = append(out, time.Month(m).String())
	}
	return englishList(out)
}

func englishDate(m time.Month, d int) string { return strconv.Itoa(d) + " " + m.String() }

func (r Rule) describeEnglish() string {
	n := max(r.Interval, 1)
	unit := map[string]string{"daily": "day", "weekly": "week", "monthly": "month"}[r.Freq]
	if unit == "" {
		unit = "year"
	}
	text := "every " + unit
	switch {
	case n > 1:
		text = "every " + englishCount(n, unit)
	case r.Freq == "weekly" && (r.WeekParity == "even" || r.WeekParity == "odd"):
		text = "every " + r.WeekParity + " week"
	}

	months := r.Months // still to be mentioned
	workday := len(r.SetPos) == 1 && (r.SetPos[0] == 1 || r.SetPos[0] == -1) && len(r.MonthDays) == 0 &&
		isWorkweek(r.Weekdays) && (r.Freq == "monthly" || r.Freq == "yearly")
	switch {
	case workday:
		word := "first"
		if r.SetPos[0] == -1 {
			word = "last"
		}
		text += " on the " + word + " working day"
	case len(r.YearDates) > 0:
		var days []Date
		for _, s := range r.YearDates {
			m, d, _ := parseYearDate(s)
			days = append(days, Date{2000, m, d})
		}
		slices.SortFunc(days, Date.Compare)
		var out []string
		for _, d := range slices.Compact(days) {
			out = append(out, englishDate(d.Month, d.Day))
		}
		text += " on " + englishList(out)
	case r.Freq == "yearly" && len(r.MonthDays) > 0 && len(months) > 0 && !slices.ContainsFunc(r.MonthDays, func(d int) bool { return d < 0 }):
		var out []string
		for _, m := range sorted(months) {
			for _, d := range sorted(r.MonthDays) {
				out = append(out, englishDate(time.Month(m), d))
			}
		}
		text += " on " + englishList(out)
		months = nil
		if len(r.Weekdays) > 0 {
			text += ", only on " + englishWeekdays(r.Weekdays)
		}
	case len(r.MonthDays) > 0:
		var days []string
		for _, d := range sorted(r.MonthDays) {
			days = append(days, position(d))
		}
		text += " on the " + englishList(days) + " day"
		if r.Freq == "yearly" && len(months) == 0 {
			text += " of every month"
		} else if r.Freq == "yearly" {
			text += " of " + englishMonths(months)
			months = nil
		}
		if len(r.Weekdays) > 0 {
			text += ", only on " + englishWeekdays(r.Weekdays)
		}
	case len(r.Weekdays) > 0:
		if r.Freq == "daily" {
			text += ", only"
		}
		text += " on " + englishWeekdays(r.Weekdays)
		if r.Freq == "yearly" {
			if len(months) > 0 {
				text += " of " + englishMonths(months)
				months = nil
			} else {
				text += " of the year"
			}
		}
	}
	if len(months) > 0 {
		if r.Freq == "yearly" {
			text += " in " + englishMonths(months)
		} else {
			text += ", only in " + englishMonths(months)
		}
	}
	if len(r.SetPos) > 0 && !workday {
		var out []string
		for _, p := range sorted(r.SetPos) {
			out = append(out, "the "+position(p))
		}
		text += ", only " + englishList(out) + " of those"
	}
	if r.Until != nil {
		text += ", until " + englishDate(r.Until.Month, r.Until.Day) + " " + strconv.Itoa(r.Until.Year)
	}
	switch {
	case r.Count == 1:
		text += ", once"
	case r.Count > 1:
		text += ", " + strconv.Itoa(r.Count) + " times"
	}
	return text
}

func (i Interval) describeEnglish() string {
	var out []string
	for _, p := range [...]struct {
		n    int
		unit string
	}{{i.Years, "year"}, {i.Months, "month"}, {i.Weeks, "week"}, {i.Days, "day"}} {
		if p.n > 0 {
			out = append(out, englishCount(p.n, p.unit))
		}
	}
	return englishList(out) + " after completion"
}
