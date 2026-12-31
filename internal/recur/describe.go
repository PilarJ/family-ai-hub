package recur

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/i18n"
)

var (
	// Indexed by time.Weekday.
	onDay   = [...]string{"v neděli", "v pondělí", "v úterý", "ve středu", "ve čtvrtek", "v pátek", "v sobotu"}
	dayAcc  = [...]string{"neděli", "pondělí", "úterý", "středu", "čtvrtek", "pátek", "sobotu"}
	dayKind = [...]int{feminine, neuter, neuter, feminine, masculine, masculine, feminine}

	monthGen = [...]string{"ledna", "února", "března", "dubna", "května", "června", "července", "srpna", "září", "října", "listopadu", "prosince"}
	monthLoc = [...]string{"lednu", "únoru", "březnu", "dubnu", "květnu", "červnu", "červenci", "srpnu", "září", "říjnu", "listopadu", "prosinci"}

	ordinals = [...][5]string{
		masculine: {"první", "druhý", "třetí", "čtvrtý", "pátý"},
		feminine:  {"první", "druhou", "třetí", "čtvrtou", "pátou"},
		neuter:    {"první", "druhé", "třetí", "čtvrté", "páté"},
	}
)

const (
	masculine = iota
	feminine
	neuter
)

// czechList joins "a, b a c".
func czechList(v []string) string {
	if len(v) < 2 {
		return strings.Join(v, "")
	}
	return strings.Join(v[:len(v)-1], ", ") + " a " + v[len(v)-1]
}

// plural picks the form for 1, 2 to 4, and 5 or more.
func plural(n int, one, few, many string) string {
	switch {
	case n == 1:
		return one
	case n >= 2 && n <= 4:
		return few
	}
	return many
}

// sorted orders positive numbers first, then those counted from the end.
func sorted(v []int) []int {
	out := slices.Clone(v)
	slices.SortFunc(out, func(a, b int) int {
		if (a < 0) != (b < 0) {
			return b - a
		}
		return a - b
	})
	return slices.Compact(out)
}

func monthDayList(days []int) string {
	var named, fromEnd []string
	for _, d := range sorted(days) {
		switch {
		case d > 0:
			named = append(named, strconv.Itoa(d)+".")
		case d == -1:
			named = append(named, "poslední")
		case d == -2:
			named = append(named, "předposlední")
		default:
			fromEnd = append(fromEnd, strconv.Itoa(-d)+". den od konce")
		}
	}
	if len(named) > 0 {
		fromEnd = append([]string{czechList(named) + " den"}, fromEnd...)
	}
	return czechList(fromEnd)
}

func ordinalDay(w weekday) string {
	g := dayKind[w.day]
	var word string
	switch {
	case w.n >= 1 && w.n <= 5:
		word = ordinals[g][w.n-1]
	case w.n == -1:
		word = "poslední"
	case w.n == -2:
		word = "předposlední"
	case w.n > 0:
		word = strconv.Itoa(w.n) + "."
	default:
		return strconv.Itoa(-w.n) + ". " + dayAcc[w.day] + " od konce"
	}
	return word + " " + dayAcc[w.day]
}

// weekdayText renders "první pondělí a poslední pátek" or "v úterý a ve středu".
func weekdayText(codes []string) string {
	var list []weekday
	for _, s := range codes {
		if w, ok := parseWeekday(s); ok {
			list = append(list, w)
		}
	}
	// Czech weeks start on Monday.
	slices.SortStableFunc(list, func(a, b weekday) int {
		if a.n != 0 || b.n != 0 {
			return 0
		}
		return int((a.day+6)%7) - int((b.day+6)%7)
	})
	var out []string
	for _, w := range list {
		if w.n == 0 {
			out = append(out, onDay[w.day])
		} else {
			out = append(out, ordinalDay(w))
		}
	}
	return czechList(out)
}

func isWorkweek(codes []string) bool {
	s := slices.Clone(codes)
	slices.Sort(s)
	return slices.Equal(slices.Compact(s), []string{"fr", "mo", "th", "tu", "we"})
}

func monthsIn(months []int) string {
	var out []string
	for _, m := range sorted(months) {
		out = append(out, monthLoc[m-1])
	}
	return "v " + czechList(out)
}

func dateText(m time.Month, d int) string {
	return strconv.Itoa(d) + ". " + monthGen[m-1]
}

// Describe renders a valid rule as short Czech, or English.
func (r Rule) Describe() string {
	if r.Validate() != nil {
		return i18n.T("neplatné opakování")
	}
	if i18n.English {
		return r.describeEnglish()
	}
	n := max(r.Interval, 1)
	every := func(one, fewUnit, manyUnit string) string {
		switch {
		case n == 1:
			return one
		case n <= 4:
			return "každé " + strconv.Itoa(n) + " " + fewUnit
		}
		return "každých " + strconv.Itoa(n) + " " + manyUnit
	}

	var text string
	months := r.Months // still to be mentioned
	switch r.Freq {
	case "daily":
		text = every("každý den", "dny", "dní")
	case "weekly":
		text = every("každý týden", "týdny", "týdnů")
		if r.WeekParity == "even" {
			text = "každý sudý týden"
		} else if r.WeekParity == "odd" {
			text = "každý lichý týden"
		}
	case "monthly":
		text = every("každý měsíc", "měsíce", "měsíců")
	default:
		text = every("každý rok", "roky", "let")
	}

	workday := len(r.SetPos) == 1 && (r.SetPos[0] == 1 || r.SetPos[0] == -1) && len(r.MonthDays) == 0 &&
		isWorkweek(r.Weekdays) && (r.Freq == "monthly" || r.Freq == "yearly")
	switch {
	case workday:
		word := "první"
		if r.SetPos[0] == -1 {
			word = "poslední"
		}
		text += " " + word + " pracovní den"
	case len(r.YearDates) > 0:
		var days []Date
		for _, s := range r.YearDates {
			m, d, _ := parseYearDate(s)
			days = append(days, Date{2000, m, d})
		}
		slices.SortFunc(days, Date.Compare)
		var out []string
		for _, d := range slices.Compact(days) {
			out = append(out, dateText(d.Month, d.Day))
		}
		text += " " + czechList(out)
	case r.Freq == "yearly" && len(r.MonthDays) > 0 && len(months) > 0 && !slices.ContainsFunc(r.MonthDays, func(d int) bool { return d < 0 }):
		var out []string
		for _, m := range sorted(months) {
			for _, d := range sorted(r.MonthDays) {
				out = append(out, dateText(time.Month(m), d))
			}
		}
		text += " " + czechList(out)
		months = nil
		if len(r.Weekdays) > 0 {
			text += ", jen " + weekdayText(r.Weekdays)
		}
	case len(r.MonthDays) > 0:
		text += " " + monthDayList(r.MonthDays)
		if r.Freq == "yearly" && len(months) == 0 {
			text += ", v každém měsíci"
		} else if r.Freq == "yearly" {
			text += " " + monthsIn(months)
			months = nil
		}
		if len(r.Weekdays) > 0 {
			text += ", jen " + weekdayText(r.Weekdays)
		}
	case len(r.Weekdays) > 0:
		if r.Freq == "daily" {
			text += ", jen"
		}
		text += " " + weekdayText(r.Weekdays)
		if r.Freq == "yearly" {
			if len(months) > 0 {
				text += " " + monthsIn(months)
				months = nil
			} else {
				text += " v roce"
			}
		}
	}
	if len(months) > 0 {
		if r.Freq == "yearly" {
			text += " " + monthsIn(months)
		} else {
			text += ", jen " + monthsIn(months)
		}
	}
	if len(r.SetPos) > 0 && !workday {
		var out []string
		for _, p := range sorted(r.SetPos) {
			switch {
			case p == -1:
				out = append(out, "poslední")
			case p == -2:
				out = append(out, "předposlední")
			case p < 0:
				out = append(out, strconv.Itoa(-p)+". od konce")
			default:
				out = append(out, strconv.Itoa(p)+".")
			}
		}
		text += ", z nich jen " + czechList(out)
	}
	if r.Until != nil {
		text += ", do " + dateText(r.Until.Month, r.Until.Day) + " " + strconv.Itoa(r.Until.Year)
	}
	if r.Count > 0 {
		text += ", celkem " + strconv.Itoa(r.Count) + "×"
	}
	return text
}
