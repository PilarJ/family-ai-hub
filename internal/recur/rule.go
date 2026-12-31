package recur

import (
	"strconv"
	"time"
)

const (
	maxInterval = 10000
	maxCount    = 100000
	maxList     = 366 // no selection has more distinct values
)

// Rule is a fixed calendar series. Its JSON form is how it is stored and what
// MCP clients send.
type Rule struct {
	Freq       string   `json:"freq"`                  // daily|weekly|monthly|yearly
	Interval   int      `json:"interval,omitempty"`    // 0 means 1
	Weekdays   []string `json:"weekdays,omitempty"`    // "mo".."su", ordinal "1mo", "-1fr" for monthly and yearly
	MonthDays  []int    `json:"month_days,omitempty"`  // 1..31, negative counts from the end
	Months     []int    `json:"months,omitempty"`      // 1..12
	YearDates  []string `json:"year_dates,omitempty"`  // "04-01", yearly only
	WeekParity string   `json:"week_parity,omitempty"` // even|odd ISO week, weekly only
	SetPos     []int    `json:"set_pos,omitempty"`
	WeekStart  string   `json:"week_start,omitempty"` // empty means "mo"
	Until      *Date    `json:"until,omitempty"`      // inclusive, last local day
	// UntilAt is the exact inclusive limit of an imported UNTIL with a time of
	// day, which a date alone cannot express.
	UntilAt *time.Time `json:"until_at,omitempty"`
	Count   int        `json:"count,omitempty"`
}

var dayCodes = [...]string{"su", "mo", "tu", "we", "th", "fr", "sa"} // indexed by time.Weekday

type weekday struct {
	n   int // 0: every such day
	day time.Weekday
}

func parseWeekday(s string) (weekday, bool) {
	if len(s) < 2 {
		return weekday{}, false
	}
	var w weekday
	num, code := s[:len(s)-2], s[len(s)-2:]
	if num != "" {
		n, err := strconv.Atoi(num)
		if err != nil || n == 0 || n < -53 || n > 53 {
			return w, false
		}
		w.n = n
	}
	for i, c := range dayCodes {
		if c == code {
			w.day = time.Weekday(i)
			return w, true
		}
	}
	return w, false
}

func parseYearDate(s string) (time.Month, int, bool) {
	t, err := time.Parse(time.DateOnly, "2000-"+s) // a leap year admits 02-29
	if err != nil {
		return 0, 0, false
	}
	return t.Month(), t.Day(), true
}

// Validate reports the first problem in Czech.
func (r Rule) Validate() error {
	switch r.Freq {
	case "daily", "weekly", "monthly", "yearly":
	default:
		return invalid("Opakování musí být denní, týdenní, měsíční nebo roční (daily, weekly, monthly, yearly).")
	}
	if r.Interval < 0 || r.Interval > maxInterval {
		return invalid("Interval musí být od 1 do %d.", maxInterval)
	}
	if r.Count < 0 || r.Count > maxCount {
		return invalid("Počet opakování musí být od 1 do %d.", maxCount)
	}
	if r.Count > 0 && (r.Until != nil || r.UntilAt != nil) {
		return invalid("Konec série zadejte buď datem, nebo počtem opakování, ne obojím.")
	}
	if r.Until != nil {
		if _, err := ParseDate(r.Until.String()); err != nil {
			return err
		}
	}
	if max(len(r.Weekdays), len(r.MonthDays), len(r.Months), len(r.YearDates), len(r.SetPos)) > maxList {
		return invalid("Výběr dnů nebo měsíců je příliš dlouhý.")
	}
	for _, s := range r.Weekdays {
		w, ok := parseWeekday(s)
		if !ok {
			return invalid("Neznámý den v týdnu. Použijte mo, tu, we, th, fr, sa, su, případně s pořadím (1mo, -1fr).")
		}
		if w.n != 0 && r.Freq != "monthly" && r.Freq != "yearly" {
			return invalid("Pořadí dne (například 1mo) lze použít jen u měsíčního a ročního opakování.")
		}
		if (r.Freq == "monthly" || len(r.Months) > 0) && (w.n > 5 || w.n < -5) {
			return invalid("V měsíci může být pořadí dne nejvýše 5.")
		}
	}
	for _, d := range r.MonthDays {
		if d == 0 || d < -31 || d > 31 {
			return invalid("Den v měsíci musí být od 1 do 31, případně záporný od konce (-1 je poslední).")
		}
	}
	if len(r.MonthDays) > 0 && r.Freq == "weekly" {
		return invalid("U týdenního opakování nelze vybrat dny v měsíci.")
	}
	for _, m := range r.Months {
		if m < 1 || m > 12 {
			return invalid("Měsíc musí být od 1 do 12.")
		}
	}
	if len(r.YearDates) > 0 {
		if r.Freq != "yearly" {
			return invalid("Pevná data v roce lze použít jen u ročního opakování.")
		}
		if len(r.Weekdays)+len(r.MonthDays)+len(r.Months)+len(r.SetPos) > 0 {
			return invalid("Pevná data v roce nelze kombinovat s dalším výběrem dnů nebo měsíců.")
		}
		for _, s := range r.YearDates {
			if _, _, ok := parseYearDate(s); !ok {
				return invalid("Datum v roce musí mít tvar MM-DD a existovat.")
			}
		}
	}
	switch r.WeekParity {
	case "":
	case "even", "odd":
		if r.Freq != "weekly" || r.Interval > 1 {
			return invalid("Sudé a liché týdny lze použít jen u týdenního opakování s intervalem 1.")
		}
	default:
		return invalid("Parita týdne musí být even (sudý) nebo odd (lichý).")
	}
	for _, p := range r.SetPos {
		if p == 0 || p < -366 || p > 366 {
			return invalid("Výběr pořadí musí být od -366 do 366 a nesmí být 0.")
		}
	}
	if len(r.SetPos) > 0 && len(r.Weekdays)+len(r.MonthDays)+len(r.Months) == 0 {
		return invalid("Výběr pořadí vyžaduje i výběr dnů nebo měsíců.")
	}
	if r.WeekStart != "" {
		if w, ok := parseWeekday(r.WeekStart); !ok || w.n != 0 {
			return invalid("Začátek týdne musí být jeden z dnů mo až su.")
		}
	}
	return nil
}

func (r Rule) weekStart() time.Weekday {
	if w, ok := parseWeekday(r.WeekStart); ok {
		return w.day
	}
	return time.Monday
}
