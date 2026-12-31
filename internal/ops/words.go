package ops

import (
	"fmt"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/recur"
)

var weekdays = [...]string{"ne", "po", "út", "st", "čt", "pá", "so"}

// When says a day, and a time if there is one, the way people do: "dnes 22:00",
// "zítra", "pá 8. 1.".
func (c *Call) When(d recur.Date, at *time.Time) string {
	if at != nil {
		d = recur.DateOf(*at, c.Location)
	}
	if d.IsZero() {
		return i18n.T("bez termínu")
	}
	today := recur.DateOf(c.Now, c.Location)
	var s string
	switch d {
	case today:
		s = i18n.T("dnes")
	case today.AddDays(1):
		s = i18n.T("zítra")
	case today.AddDays(-1):
		s = i18n.T("včera")
	default:
		if i18n.English {
			layout := "Mon 2 Jan"
			if d.Year != today.Year {
				layout += " 2006"
			}
			s = d.In(time.UTC).Format(layout)
			break
		}
		s = fmt.Sprintf("%s %d. %d.", weekdays[d.Weekday()], d.Day, int(d.Month))
		if d.Year != today.Year {
			s += fmt.Sprintf(" %d", d.Year)
		}
	}
	if at != nil {
		s += " " + at.In(c.Location).Format("15:04")
	}
	return s
}
