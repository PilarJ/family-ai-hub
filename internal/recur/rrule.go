package recur

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	icsDate = "20060102"
	icsTime = "20060102T150405"
)

var freqs = map[string]string{"DAILY": "daily", "WEEKLY": "weekly", "MONTHLY": "monthly", "YEARLY": "yearly"}

// ParseRRULE reads an RFC 5545 RRULE value. loc is the zone of DTSTART.
// Anything it cannot follow exactly is an error. Series built from the result
// need StartCounts.
func ParseRRULE(s string, loc *time.Location) (Rule, error) {
	var r Rule
	s = strings.ToUpper(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "RRULE:")
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ";") {
		if part == "" {
			continue
		}
		name, value, ok := strings.Cut(part, "=")
		if !ok || value == "" {
			return Rule{}, invalid("Pravidlo opakování RRULE má neplatný tvar.")
		}
		if seen[name] {
			return Rule{}, invalid("Část %s je v pravidle opakování dvakrát.", clip(name))
		}
		seen[name] = true
		var err error
		switch name {
		case "FREQ":
			if r.Freq = freqs[value]; r.Freq == "" {
				return Rule{}, invalid("Opakování s frekvencí %s zatím nepodporujeme.", clip(value))
			}
		case "INTERVAL":
			r.Interval, err = positive(name, value)
			// 1 is the default; keeping it out makes equal rules equal.
			if r.Interval == 1 {
				r.Interval = 0
			}
		case "COUNT":
			r.Count, err = positive(name, value)
		case "UNTIL":
			err = r.parseUntil(value, loc)
		case "BYDAY":
			for _, d := range strings.Split(value, ",") {
				r.Weekdays = append(r.Weekdays, strings.ToLower(strings.TrimPrefix(d, "+")))
			}
		case "BYMONTHDAY":
			r.MonthDays, err = numbers(name, value)
		case "BYMONTH":
			r.Months, err = numbers(name, value)
		case "BYSETPOS":
			r.SetPos, err = numbers(name, value)
		case "WKST":
			if value != "MO" {
				r.WeekStart = strings.ToLower(value)
			}
		default:
			return Rule{}, invalid("Část %s pravidla opakování zatím nepodporujeme.", clip(name))
		}
		if err != nil {
			return Rule{}, err
		}
	}
	if r.Freq == "" {
		return Rule{}, invalid("V pravidle opakování chybí FREQ.")
	}
	if err := r.Validate(); err != nil {
		return Rule{}, err
	}
	return r, nil
}

// clip keeps echoed foreign input short.
func clip(s string) string {
	if len(s) > 20 {
		return strings.ToValidUTF8(s[:20], "")
	}
	return s
}

func positive(name, v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, invalid("Část %s musí být kladné číslo.", name)
	}
	return n, nil
}

func numbers(name, v string) ([]int, error) {
	var out []int
	for _, s := range strings.Split(v, ",") {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil, invalid("Část %s musí obsahovat čísla.", name)
		}
		out = append(out, n)
	}
	return out, nil
}

func (r *Rule) parseUntil(v string, loc *time.Location) error {
	if t, err := time.Parse(icsDate, v); err == nil {
		d := dateOfUTC(t)
		r.Until = &d
		return nil
	}
	local, utc := strings.CutSuffix(v, "Z")
	t, err := time.Parse(icsTime, local)
	if err != nil {
		return invalid("Část UNTIL musí být datum nebo datum a čas podle RFC 5545.")
	}
	if !utc {
		t = resolve(dateOfUTC(t), t.Hour(), t.Minute(), loc).Add(time.Duration(t.Second()) * time.Second).UTC()
	}
	d := DateOf(t, loc)
	r.Until, r.UntilAt = &d, &t
	return nil
}

// RRULE writes the RFC 5545 value, or fails when the rule has no such form.
// For a timed series use Series.RRULE, which writes UNTIL in UTC.
func (r Rule) RRULE() (string, error) {
	if err := r.Validate(); err != nil {
		return "", err
	}
	if r.WeekParity != "" {
		return "", invalid("Sudé a liché týdny nelze vyjádřit v RRULE.")
	}
	months, monthDays := r.Months, r.MonthDays
	if len(r.YearDates) > 0 {
		var err error
		if months, monthDays, err = splitYearDates(r.YearDates); err != nil {
			return "", err
		}
	}
	parts := []string{"FREQ=" + strings.ToUpper(r.Freq)}
	add := func(name, value string) {
		if value != "" {
			parts = append(parts, name+"="+value)
		}
	}
	if r.Interval > 1 {
		add("INTERVAL", strconv.Itoa(r.Interval))
	}
	if r.Count > 0 {
		add("COUNT", strconv.Itoa(r.Count))
	}
	switch {
	case r.UntilAt != nil:
		add("UNTIL", r.UntilAt.UTC().Format(icsTime)+"Z")
	case r.Until != nil:
		add("UNTIL", r.Until.utc().Format(icsDate))
	}
	add("BYMONTH", joinInts(months))
	add("BYMONTHDAY", joinInts(monthDays))
	add("BYDAY", strings.ToUpper(strings.Join(r.Weekdays, ",")))
	add("BYSETPOS", joinInts(r.SetPos))
	if r.weekStart() != time.Monday {
		add("WKST", strings.ToUpper(r.WeekStart))
	}
	return strings.Join(parts, ";"), nil
}

// splitYearDates works only when the dates are every listed day of every
// listed month, because RRULE combines BYMONTH and BYMONTHDAY that way.
func splitYearDates(dates []string) (months, days []int, err error) {
	unique := map[string]bool{}
	for _, s := range dates {
		m, d, _ := parseYearDate(s)
		months, days = append(months, int(m)), append(days, d)
		unique[s] = true
	}
	slices.Sort(months)
	slices.Sort(days)
	months, days = slices.Compact(months), slices.Compact(days)
	if len(months)*len(days) != len(unique) {
		return nil, nil, invalid("Tato kombinace dat v roce nelze vyjádřit jedním pravidlem RRULE.")
	}
	return months, days, nil
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ",")
}

// RRULE writes the rule of the series as it must appear next to its DTSTART.
// DTSTART should be the first occurrence, or importers will add one.
func (s Series) RRULE() (string, error) {
	c, err := s.compile()
	if err != nil {
		return "", err
	}
	if s.Rule == nil {
		return "", invalid("Série se neopakuje.")
	}
	r := *s.Rule
	// RFC 5545: UNTIL has the value type of DTSTART, a date or a UTC date-time.
	// Dropping UntilAt of an all-day series loses nothing, as local midnight of
	// the Until day is never past it.
	if s.Time == "" && r.Until != nil {
		r.UntilAt = nil
	}
	if s.Time != "" && r.Until != nil && r.UntilAt == nil {
		end := resolve(r.Until.AddDays(1), 0, 0, c.loc).Add(-time.Second).UTC()
		r.UntilAt = &end
	}
	return r.RRULE()
}
