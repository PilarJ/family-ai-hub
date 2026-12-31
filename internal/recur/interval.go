package recur

import (
	"strconv"
	"time"

	"familyhub/internal/i18n"
)

// Interval counts from the day a task was really done.
type Interval struct {
	Days   int `json:"days,omitempty"`
	Weeks  int `json:"weeks,omitempty"`
	Months int `json:"months,omitempty"`
	Years  int `json:"years,omitempty"`
}

func (i Interval) Validate() error {
	for _, p := range [...]struct{ n, max int }{{i.Days, 3660}, {i.Weeks, 520}, {i.Months, 1200}, {i.Years, 100}} {
		if p.n < 0 || p.n > p.max {
			return invalid("Interval po dokončení je mimo rozsah (nejvýše 3660 dní, 520 týdnů, 1200 měsíců nebo 100 let).")
		}
	}
	if i == (Interval{}) {
		return invalid("Zadejte, za jak dlouho po dokončení se má úkol opakovat.")
	}
	return nil
}

// Next adds years and months first, staying at the end of a shorter month,
// then weeks and days.
func (i Interval) Next(done Date) Date {
	month := time.Date(done.Year+i.Years, done.Month+time.Month(i.Months), 1, 0, 0, 0, 0, time.UTC)
	d := Date{month.Year(), month.Month(), min(done.Day, monthLen(month.Year(), month.Month()))}
	return d.AddDays(7*i.Weeks + i.Days)
}

// Describe renders the interval as "90 dní po dokončení".
func (i Interval) Describe() string {
	if i18n.English {
		return i.describeEnglish()
	}
	var out []string
	add := func(n int, one, few, many string) {
		if n > 0 {
			out = append(out, strconv.Itoa(n)+" "+plural(n, one, few, many))
		}
	}
	add(i.Years, "rok", "roky", "let")
	add(i.Months, "měsíc", "měsíce", "měsíců")
	add(i.Weeks, "týden", "týdny", "týdnů")
	add(i.Days, "den", "dny", "dní")
	return czechList(out) + " po dokončení"
}
