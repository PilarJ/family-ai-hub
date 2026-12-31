package todo

import (
	"context"
	"slices"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
)

// Repeat is how a client describes a repetition: fixed days of the calendar, or
// a time counted from the day the task was really done.
type Repeat struct {
	Freq       string   `json:"freq" desc:"daily, weekly, monthly, yearly = pevné dny v kalendáři. after_done = počítá se od skutečného dokončení (after_days atd.)." enum:"daily,weekly,monthly,yearly,after_done"`
	Interval   int      `json:"interval,omitempty" desc:"Každý kolikátý den, týden, měsíc nebo rok; výchozí 1." min:"1" max:"1000"`
	Weekdays   []string `json:"weekdays,omitempty" desc:"Dny mo, tu, we, th, fr, sa, su. U měsíců i pořadí: 1mo první pondělí, -1fr poslední pátek." max:"14"`
	MonthDays  []int    `json:"month_days,omitempty" desc:"Dny v měsíci 1–31, -1 je poslední." max:"31"`
	Months     []int    `json:"months,omitempty" desc:"Měsíce 1–12." max:"12"`
	YearDates  []string `json:"year_dates,omitempty" desc:"Data v roce MM-DD, například 04-01 a 11-01 pro přezutí. Jen s yearly." max:"24"`
	WeekParity string   `json:"week_parity,omitempty" desc:"Jen sudé (even) nebo liché (odd) týdny. Jen s weekly." enum:"even,odd"`
	Until      string   `json:"until,omitempty" desc:"Poslední den série RRRR-MM-DD."`
	Count      int      `json:"count,omitempty" desc:"Počet výskytů celkem." min:"1" max:"10000"`

	AfterDays   int `json:"after_days,omitempty" desc:"S after_done: dní od dokončení." min:"1" max:"10000"`
	AfterWeeks  int `json:"after_weeks,omitempty" desc:"S after_done: týdnů od dokončení." min:"1" max:"1000"`
	AfterMonths int `json:"after_months,omitempty" desc:"S after_done: měsíců od dokončení." min:"1" max:"600"`
	AfterYears  int `json:"after_years,omitempty" desc:"S after_done: roků od dokončení." min:"1" max:"50"`
}

func (r Repeat) parts() (*recur.Rule, *recur.Interval, error) {
	after := recur.Interval{Days: r.AfterDays, Weeks: r.AfterWeeks, Months: r.AfterMonths, Years: r.AfterYears}
	if r.Freq == "after_done" {
		if r.Interval != 0 || r.Weekdays != nil || r.MonthDays != nil || r.Months != nil || r.YearDates != nil || r.WeekParity != "" || r.Until != "" || r.Count != 0 {
			return nil, nil, domain.ErrInvalid.WithMessage(i18n.T("U opakování od dokončení zadejte jen after_days, after_weeks, after_months nebo after_years."))
		}
		if err := after.Validate(); err != nil {
			return nil, nil, public(err)
		}
		return nil, &after, nil
	}
	if after != (recur.Interval{}) {
		return nil, nil, domain.ErrInvalid.WithMessage(i18n.T("Hodnoty after_* patří jen k freq after_done."))
	}
	rule := recur.Rule{Freq: r.Freq, Interval: r.Interval, Weekdays: r.Weekdays, MonthDays: r.MonthDays, Months: r.Months,
		YearDates: r.YearDates, WeekParity: r.WeekParity, Count: r.Count}
	if r.Until != "" {
		d, err := recur.ParseDate(r.Until)
		if err != nil {
			return nil, nil, domain.ErrInvalid.WithMessage(i18n.T("Konec série napište jako RRRR-MM-DD."))
		}
		rule.Until = &d
	}
	if err := rule.Validate(); err != nil {
		return nil, nil, public(err)
	}
	return &rule, nil, nil
}

// public passes on the Czech reasons of package recur.
func public(err error) error {
	return domain.ErrInvalid.WithMessage(strings.TrimSuffix(domain.AsError(err).Message, "."))
}

// due is a term: a day, and a local time or none.
type due struct {
	day  recur.Date
	time string // HH:MM
	at   *time.Time
	only bool // only a time was given: the day is today
}

var dueHelp = i18n.T("Termín místním časem domácnosti: RRRR-MM-DD je celý den, RRRR-MM-DDTHH:MM přesný čas, samotné HH:MM znamená dnes.")

func parseDue(s string, now time.Time, loc *time.Location) (*due, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	bad := domain.ErrInvalid.WithMessage(dueHelp)
	if len(s) > 16 {
		// With an offset the moment is exact and the zone only shows it.
		at, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, bad
		}
		at = at.UTC()
		return &due{day: recur.DateOf(at, loc), time: at.In(loc).Format("15:04"), at: &at}, nil
	}
	d := &due{}
	day, clock, timed := strings.Cut(strings.Replace(s, " ", "T", 1), "T")
	if !timed && strings.Contains(s, ":") {
		d.day, clock, timed, d.only = recur.DateOf(now, loc), s, true, true
	} else {
		var err error
		if d.day, err = recur.ParseDate(day); err != nil {
			return nil, bad
		}
	}
	if timed {
		at, err := recur.LocalTime(d.day, clock, loc)
		if err != nil {
			return nil, bad
		}
		d.time, d.at = clock, &at
	}
	return d, nil
}

// future refuses a moment that has passed: the Hub does not guess another day.
func (d *due) future(c *ops.Call) error {
	if d == nil {
		return nil
	}
	if d.at != nil && d.at.Before(c.Now) {
		return domain.ErrInvalid.WithMessage(i18n.T("Čas ") + c.When(d.day, d.at) + i18n.T(" už uplynul, je ") + c.When(recur.Date{}, &c.Now) + i18n.T(". Upřesněte den."))
	}
	return nil
}

func zone(c *ops.Call, name string) (*time.Location, error) {
	if name == "" {
		return c.Location, nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil || name == "Local" {
		return nil, domain.ErrInvalid.WithMessage(i18n.T("Neznámá časová zóna. Použijte název jako Europe/Prague."))
	}
	return loc, nil
}

func reminders(list []string, loc *time.Location) ([]time.Time, error) {
	out := []time.Time{}
	for _, s := range list {
		d, err := parseDue(s, time.Time{}, loc)
		if err != nil || d == nil || d.at == nil || d.only {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Čas upozornění napište jako RRRR-MM-DDTHH:MM."))
		}
		out = append(out, *d.at)
	}
	slices.SortFunc(out, time.Time.Compare)
	return slices.Compact(out), nil
}

func minutes(list []int) ([]int, error) {
	for _, m := range list {
		if m < 0 || m > 60*24*60 {
			return nil, domain.ErrInvalid.WithMessage(i18n.T("Předstih upozornění je 0 až 86400 minut (60 dní)."))
		}
	}
	out := slices.Clone(list)
	slices.Sort(out)
	return slices.Compact(out), nil
}

// people resolves names among those who can read the space.
func people(ctx context.Context, c *ops.Call, spaceID string, names []string) ([]core.Person, error) {
	var out []core.Person
	for _, n := range names {
		p, err := core.FindReader(ctx, c, spaceID, n)
		if err != nil {
			return nil, err
		}
		if !slices.ContainsFunc(out, func(o core.Person) bool { return o.ID == p.ID }) {
			out = append(out, p)
		}
	}
	return out, nil
}

func ids(list []core.Person) []string {
	out := make([]string, len(list))
	for i, p := range list {
		out[i] = p.ID
	}
	return out
}
