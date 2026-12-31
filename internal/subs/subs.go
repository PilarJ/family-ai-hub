// Package subs keeps subscriptions and repeated payments of the household: what
// is paid when, what it costs and until when it can be cancelled. It never pays
// and never cancels anything.
package subs

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"
	"familyhub/internal/recur"

	"github.com/jackc/pgx/v5"
)

// Kind of the records.
const Kind = "sub"

// Status of a subscription.
const (
	Active = "active"
	Paused = "paused"
	Ended  = "ended"
)

// Category names in Czech.
var Categories = []struct{ Key, Name string }{
	{"family", i18n.T("Rodinná služba")}, {"ai", i18n.T("AI nástroj")}, {"hosting", "Hosting"}, {"domain", i18n.T("Doména")}, {"other", i18n.T("Ostatní")},
}

// Periods a payment may repeat in.
var Periods = []struct {
	Key, Name string
	Every     recur.Interval
}{
	{"weekly", i18n.T("týdně"), recur.Interval{Weeks: 1}},
	{"monthly", i18n.T("měsíčně"), recur.Interval{Months: 1}},
	{"quarterly", i18n.T("čtvrtletně"), recur.Interval{Months: 3}},
	{"half_year", i18n.T("půlročně"), recur.Interval{Months: 6}},
	{"yearly", i18n.T("ročně"), recur.Interval{Years: 1}},
}

func init() {
	core.Register(core.Kind{Name: Kind, Module: domain.ModSubs, Label: i18n.T("Předplatné"), Table: "subs", URL: "/subs/", Tool: "sub_get"})
}

type price struct {
	From     recur.Date `json:"from"` // empty = from the beginning
	Minor    int64      `json:"minor"`
	Currency string     `json:"currency"`
}

type pause struct {
	From recur.Date `json:"from"`
	To   recur.Date `json:"to"` // exclusive; empty = still paused
}

// PriceAt is one price of the history.
type PriceAt struct {
	From     *recur.Date `json:"from,omitempty"` // empty = from the beginning
	Amount   float64     `json:"amount"`
	Currency string      `json:"currency"`
}

// Sub is a subscription as it is returned.
type Sub struct {
	core.Object
	Category    string      `json:"category"`
	Owner       string      `json:"owner"`
	Note        string      `json:"note,omitempty"`
	URL         string      `json:"manage_url,omitempty"`
	Amount      float64     `json:"amount"` // of the next payment
	Currency    string      `json:"currency"`
	Period      string      `json:"period"`
	PeriodText  string      `json:"period_text"`
	Status      string      `json:"status"`
	NextPayment *recur.Date `json:"next_payment,omitempty"`
	AutoRenew   bool        `json:"auto_renew"`
	TrialEnd    *recur.Date `json:"trial_end,omitempty"`
	InTrial     bool        `json:"in_trial"`
	CancelBy    *recur.Date `json:"cancel_by,omitempty"` // the nearest last day to cancel
	RemindDays  int         `json:"remind_days"`
	EndsOn      *recur.Date `json:"ends_on,omitempty"`
	Prices      []PriceAt   `json:"prices"`

	// OwnerID tells apart two people of one name.
	OwnerID    string `json:"-"`
	every      recur.Interval
	anchor     recur.Date
	cancelDays *int
	prices     []price
	pauses     []pause
	history    []era
	ended      recur.Date
}

const columns = core.Columns + `, s.owner_id::text, ow.display_name, s.category, s.note, s.url, s.period, s.anchor::text, s.auto_renew,
	coalesce(s.trial_end::text,''), s.cancel_days, s.remind_days, s.prices, s.pauses, coalesce(s.ended_on::text,''), s.history`

const from = core.From + ` JOIN subs s ON s.object_id=o.id JOIN principals ow ON ow.id=s.owner_id `

func scan(c *ops.Call, r pgx.CollectableRow) (s Sub, err error) {
	var anchor, trial, ended string
	if err = r.Scan(append(s.Dest(), &s.OwnerID, &s.Owner, &s.Category, &s.Note, &s.URL, &s.every, &anchor, &s.AutoRenew,
		&trial, &s.cancelDays, &s.RemindDays, &s.prices, &s.pauses, &ended, &s.history)...); err != nil {
		return s, err
	}
	s.Object.Done(c.ID)
	if s.anchor, err = recur.ParseDate(anchor); err != nil {
		return s, err
	}
	if trial != "" {
		d, err := recur.ParseDate(trial)
		if err != nil {
			return s, err
		}
		s.TrialEnd = &d
	}
	if ended != "" {
		if s.ended, err = recur.ParseDate(ended); err != nil {
			return s, err
		}
		s.EndsOn = &s.ended
	}
	s.describe(recur.DateOf(c.Now, c.Location))
	return s, nil
}

// describe fills what depends on the present day.
func (s *Sub) describe(today recur.Date) {
	s.Period, s.PeriodText = periodOf(s.every)
	switch {
	case !s.ended.IsZero() && !s.ended.After(today):
		s.Status = Ended
	case s.pausedOn(today):
		s.Status = Paused
	default:
		s.Status = Active
	}
	s.InTrial = s.TrialEnd != nil && !today.After(*s.TrialEnd) && s.Status != Ended
	at := today
	if next, ok := s.next(today); ok {
		s.NextPayment, at = &next, next
	}
	p := s.priceOn(at)
	s.Amount, s.Currency = float64(p.Minor)/100, p.Currency
	if d, ok := s.deadline(today); ok {
		s.CancelBy = &d
	}
	s.Prices = make([]PriceAt, len(s.prices))
	for i, p := range s.prices {
		s.Prices[i] = PriceAt{Amount: float64(p.Minor) / 100, Currency: p.Currency}
		if !p.From.IsZero() {
			from := p.From
			s.Prices[i].From = &from
		}
	}
}

func periodOf(every recur.Interval) (key, name string) {
	for _, p := range Periods {
		if p.Every == every {
			return p.Key, p.Name
		}
	}
	return "", ""
}

func (s Sub) pausedOn(d recur.Date) bool {
	return slices.ContainsFunc(s.pauses, func(p pause) bool {
		return !d.Before(p.From) && (p.To.IsZero() || d.Before(p.To))
	})
}

// era is a schedule that was replaced: its payments before Until stay.
type era struct {
	Anchor recur.Date     `json:"anchor"`
	Every  recur.Interval `json:"every"`
	Until  recur.Date     `json:"until"`
}

// payment is the k-th one, always counted from the anchor: a day that a shorter
// month or year does not have (31st, 29 February) returns when it exists again.
func payment(anchor recur.Date, e recur.Interval, k int) recur.Date {
	return recur.Interval{Days: k * e.Days, Weeks: k * e.Weeks, Months: k * e.Months, Years: k * e.Years}.Next(anchor)
}

// maxPayments bounds a walk from an anchor far in the past.
const maxPayments = 20000

// each yields the dates that are really charged, from the given day on, until
// yield says no: not in the free trial, not while paused, not after the end.
func (s Sub) each(since recur.Date, yield func(recur.Date) bool) {
	var start recur.Date
	for _, e := range s.history {
		if start.Before(since) {
			start = since
		}
		if !s.walk(e.Anchor, e.Every, start, e.Until, yield) {
			return
		}
		start = e.Until
	}
	if start.Before(since) {
		start = since
	}
	s.walk(s.anchor, s.every, start, recur.Date{}, yield)
}

// walk goes through one schedule in [since, until), an empty until is open. It
// says whether a later schedule may go on.
func (s Sub) walk(anchor recur.Date, every recur.Interval, since, until recur.Date, yield func(recur.Date) bool) bool {
	for k := range maxPayments {
		d := payment(anchor, every, k)
		// This schedule's own end first: an end or a pause that lies behind it
		// must not stop the one that follows.
		if !until.IsZero() && !d.Before(until) {
			return true
		}
		if !s.ended.IsZero() && !d.Before(s.ended) || d.Year > 9999 {
			return false
		}
		if open := len(s.pauses) - 1; open >= 0 && s.pauses[open].To.IsZero() && !d.Before(s.pauses[open].From) {
			return false
		}
		if d.Before(since) || s.pausedOn(d) || s.TrialEnd != nil && !d.After(*s.TrialEnd) {
			continue
		}
		if !yield(d) {
			return false
		}
	}
	return true
}

// keepPast records the schedule that was in force until the given day, if it
// charged anything that a new one would lose.
func (s *Sub) keepPast(was Sub, until recur.Date) {
	if s.anchor == was.anchor && s.every == was.every {
		return
	}
	// What was arranged to change on a later day gives way: the new schedule
	// holds from until on.
	if i := slices.IndexFunc(was.history, func(e era) bool { return !e.Until.Before(until) }); i >= 0 {
		s.history = slices.Clone(was.history[:i+1])
		s.history[i].Until = until
		return
	}
	if len(was.between(recur.Date{}, until.AddDays(-1))) > 0 {
		s.history = append(slices.Clone(was.history), era{was.anchor, was.every, until})
	}
}

// Between lists the charged days of [from, to].
func (s Sub) between(from, to recur.Date) (out []recur.Date) {
	s.each(from, func(d recur.Date) bool {
		if d.After(to) {
			return false
		}
		out = append(out, d)
		return true
	})
	return out
}

func (s Sub) next(today recur.Date) (next recur.Date, ok bool) {
	s.each(today, func(d recur.Date) bool {
		next, ok = d, true
		return false
	})
	return next, ok
}

// deadline is the nearest last day to cancel that has not passed.
func (s Sub) deadline(today recur.Date) (day recur.Date, ok bool) {
	if s.cancelDays == nil {
		return day, false
	}
	s.each(today.AddDays(*s.cancelDays), func(d recur.Date) bool {
		day, ok = d.AddDays(-*s.cancelDays), true
		return false
	})
	return day, ok
}

// CancelLead is how many days before a payment the last day to cancel is, nil
// without such a rule. It stands even while there is no date to show.
func (s Sub) CancelLead() *int { return s.cancelDays }

// ahead is how far past the lead the reminders are written; the job moves them on.
const ahead = 31

// deadlines are those to remind of now: the nearest one and every further one
// whose lead may begin before they are planned again. A lead longer than the
// period thus reaches past the nearest. Those of the last back days are listed
// too, to make up what was missed.
func (s Sub) deadlines(today recur.Date, back int) (out []recur.Date) {
	if s.cancelDays == nil {
		return nil
	}
	last := today.AddDays(s.RemindDays + ahead)
	s.each(today.AddDays(*s.cancelDays-back), func(d recur.Date) bool {
		day := d.AddDays(-*s.cancelDays)
		if len(out) > 0 && !out[len(out)-1].Before(today) && day.After(last) {
			return false
		}
		out = append(out, day)
		return true
	})
	return out
}

func (s Sub) priceOn(d recur.Date) price {
	p := s.prices[0]
	for _, x := range s.prices[1:] {
		if !x.From.After(d) {
			p = x
		}
	}
	return p
}

// Money writes an amount the way of the language: 1 234,50 CZK in Czech.
func Money(amount float64, currency string) string {
	minor := int64(math.Round(amount * 100))
	whole := strconv.FormatInt(minor/100, 10)
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + " " + whole[i:]
	}
	if f := minor % 100; f != 0 {
		whole += i18n.Decimal(fmt.Sprintf(".%02d", f))
	}
	return whole + " " + currency
}

// Day writes a date as people read it.
func Day(d recur.Date) string { return d.In(time.UTC).Format(i18n.T("2. 1. 2006")) }

// Text is the sentence for a person.
func (s Sub) Text() string {
	out := fmt.Sprintf(i18n.T("Předplatné „%s“: %s %s."), s.Title, Money(s.Amount, s.Currency), s.PeriodText)
	switch s.Status {
	case Ended:
		out += i18n.T(" Ukončené.")
	case Paused:
		out += i18n.T(" Pozastavené.")
	}
	if s.NextPayment != nil {
		out += i18n.T(" Další platba ") + Day(*s.NextPayment) + "."
	}
	if s.InTrial {
		out += i18n.T(" Zkušební období do ") + Day(*s.TrialEnd) + "."
	}
	if s.CancelBy != nil && s.Status == Active {
		out += i18n.T(" Zrušit lze nejpozději ") + Day(*s.CancelBy) + "."
	}
	return out + i18n.T(" Vidí: ") + s.Visibility + "."
}

// query is the only reader of subscriptions for a caller: visibility is in it.
func query(ctx context.Context, c *ops.Call, where string, args pgx.NamedArgs) ([]Sub, error) {
	rows, err := c.Tx.Query(ctx, `SELECT `+columns+from+` WHERE `+core.Visible("o")+` AND (`+where+`)
		ORDER BY lower(o.title), o.id`, core.Args(c, args))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Sub, error) { return scan(c, r) })
}

// Get reads a subscription the caller can see.
func Get(ctx context.Context, c *ops.Call, id string) (Sub, error) {
	if !core.ValidID(id) {
		return Sub{}, domain.ErrNotFound
	}
	list, err := query(ctx, c, `o.id=@id`, pgx.NamedArgs{"id": id})
	if err != nil {
		return Sub{}, err
	}
	if len(list) == 0 {
		return Sub{}, domain.ErrNotFound
	}
	return list[0], nil
}

// Equivalent is what the running subscriptions cost per month and per year in
// one currency. Currencies are never added together.
type Equivalent struct {
	Currency string  `json:"currency"`
	Monthly  float64 `json:"monthly"`
	Yearly   float64 `json:"yearly"`
}

// equivalents counts those that run now; a free trial counts with its price.
func equivalents(list []Sub) []Equivalent {
	year := map[string]float64{}
	for _, s := range list {
		if s.Status != Active || s.NextPayment == nil {
			continue
		}
		e := s.every
		var perYear float64
		if months := 12*e.Years + e.Months; months > 0 {
			perYear = 12 / float64(months)
		} else {
			perYear = 365.25 / float64(7*e.Weeks+e.Days)
		}
		year[s.Currency] += s.Amount * perYear
	}
	out := make([]Equivalent, 0, len(year))
	for cur, sum := range year {
		out = append(out, Equivalent{cur, math.Round(sum/12*100) / 100, math.Round(sum*100) / 100})
	}
	slices.SortFunc(out, func(a, b Equivalent) int { return strings.Compare(a.Currency, b.Currency) })
	return out
}

// nine o'clock of a local day.
func morning(d recur.Date, loc *time.Location) time.Time {
	at, _ := recur.LocalTime(d, "09:00", loc) // a constant time cannot be wrong
	return at
}
