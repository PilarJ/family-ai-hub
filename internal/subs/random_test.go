package subs_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/subs"
)

// The model below goes through the days one by one and shares no code with the
// Hub: which schedule holds on a day, whether it has a payment there, and
// whether the trial, a pause or the end takes it away.

type schedule struct {
	from   time.Time // zero = from the beginning
	anchor time.Time
	every  string
}

type span struct{ from, to time.Time } // to zero = still paused

type book struct {
	schedules    []schedule
	pauses       []span
	ended, trial time.Time
}

func ymd(t time.Time) string { return t.Format("2006-01-02") }

// nth is the k-th payment: months are counted from the anchor and a day that a
// month does not have is its last one.
func nth(anchor time.Time, every string, k int) time.Time {
	if every == "weekly" {
		return anchor.AddDate(0, 0, 7*k)
	}
	months := map[string]int{"monthly": 1, "quarterly": 3, "half_year": 6, "yearly": 12}[every] * k
	first := time.Date(anchor.Year(), anchor.Month()+time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	return first.AddDate(0, 0, min(anchor.Day(), first.AddDate(0, 1, -1).Day())-1)
}

func (b book) paused(d time.Time) bool {
	return slices.ContainsFunc(b.pauses, func(p span) bool {
		return !d.Before(p.from) && (p.to.IsZero() || d.Before(p.to))
	})
}

// charged lists the days paid in [since, to].
func (b book) charged(since, to time.Time) (out []string) {
	paid := map[string]bool{}
	for i, s := range b.schedules {
		for k := 0; ; k++ {
			d := nth(s.anchor, s.every, k)
			if d.After(to) {
				break
			}
			if !d.Before(s.from) && (i+1 == len(b.schedules) || d.Before(b.schedules[i+1].from)) {
				paid[ymd(d)] = true
			}
		}
	}
	for d := since; !d.After(to); d = d.AddDate(0, 0, 1) {
		if paid[ymd(d)] && d.After(b.trial) && !b.paused(d) && (b.ended.IsZero() || d.Before(b.ended)) {
			out = append(out, ymd(d))
		}
	}
	return out
}

var beginning = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// reschedule makes another schedule hold from a day on. What was paid before
// stays; with nothing paid yet there is nothing to keep.
func (b *book) reschedule(day, anchor time.Time, every string) {
	last := b.schedules[len(b.schedules)-1]
	if last.anchor.Equal(anchor) && last.every == every {
		return
	}
	b.schedules = slices.Clone(b.schedules)
	// A change arranged for this day or a later one gives way.
	later := false
	for len(b.schedules) > 1 && !b.schedules[len(b.schedules)-1].from.Before(day) {
		b.schedules, later = b.schedules[:len(b.schedules)-1], true
	}
	if !later && len(b.charged(beginning, day.AddDate(0, 0, -1))) == 0 {
		b.schedules[len(b.schedules)-1].anchor, b.schedules[len(b.schedules)-1].every = anchor, every
		return
	}
	b.schedules = append(b.schedules, schedule{day, anchor, every})
}

// Z51: the calendar, the next payment and the reminders say what a walk through
// the days says, whatever was changed, paused or ended on the way.
// HUB_SEEDS=n runs that many lives instead of the fixed ones.
func TestCalendarAgainstDayByDay(t *testing.T) {
	seeds := 25
	if n, err := strconv.Atoi(os.Getenv("HUB_SEEDS")); err == nil {
		seeds = n
	}
	w := famtest.New(t, catalog)
	for seed := range seeds {
		// The clock starts again, so do the regular jobs.
		_, err := w.Pool.Exec(ctx, `DELETE FROM jobs`)
		w.Must(err)
		life(t, w, uint64(seed))
		if t.Failed() {
			return
		}
		_, err = w.Pool.Exec(ctx, `UPDATE objects SET deleted_at=now() WHERE deleted_at IS NULL`)
		w.Must(err)
	}
}

func life(t *testing.T, w *famtest.World, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 51))
	w.SetClock("2026-12-30 10:00")
	now := w.Clock().Add(12345 * time.Millisecond)
	w.Advance(12345 * time.Millisecond)
	today := func() time.Time {
		y, m, d := now.In(famtest.Prague).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	pass := func(days int) {
		d := time.Duration(days)*24*time.Hour + time.Duration(r.IntN(9000))*time.Millisecond
		now = now.Add(d)
		w.Advance(d)
	}
	around := func(back, ahead int) time.Time { return today().AddDate(0, 0, r.IntN(back+ahead+1)-back) }
	periods := []string{"weekly", "monthly", "monthly", "quarterly", "half_year", "yearly"}
	every := func() string { return periods[r.IntN(len(periods))] }

	b := book{schedules: []schedule{{anchor: around(0, 60), every: every()}}}
	cancel := r.IntN(6)
	first := b.schedules[0]
	in := args{"service": "Služba", "amount": 100, "period": first.every, "next_payment": ymd(first.anchor)}
	if r.IntN(5) == 0 {
		b.trial = around(0, 40)
		in["trial_end"] = ymd(b.trial)
	}
	paid := b.charged(today(), today().AddDate(3, 0, 0))
	// The last day to cancel belongs to the first payment there is.
	firstPaid, _ := time.Parse("2006-01-02", paid[0])
	in["cancel_by"] = ymd(firstPaid.AddDate(0, 0, -cancel))
	log := []string{fmt.Sprintf("%s create %v", ymd(today()), in)}
	fatal := func(format string, a ...any) {
		t.Helper()
		t.Fatalf("seed %d: %s\n%s", seed, fmt.Sprintf(format, a...), strings.Join(log, "\n"))
	}
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", in)
	if cancelBy := in["cancel_by"].(string); cancelBy < ymd(today()) {
		// Told for a day gone by, it is measured to the payment from today on.
		from, _ := time.Parse("2006-01-02", cancelBy)
		cancel = int(firstPaid.Sub(from).Hours() / 24)
	}
	id := s.ID

	for range 14 {
		next := ""
		if later := b.charged(today(), today().AddDate(5, 0, 0)); len(later) > 0 {
			next = later[0]
		}
		current := b.schedules[len(b.schedules)-1]
		open := len(b.pauses) > 0 && b.pauses[len(b.pauses)-1].to.IsZero()
		ended := !b.ended.IsZero() && !b.ended.After(today())
		do := func(op string, a args, may bool) bool {
			t.Helper()
			a["id"] = id
			log = append(log, fmt.Sprintf("%s %s %v", ymd(today()), op, a))
			_, err := famtest.Try[subs.Sub](w, "adam", op, a)
			switch {
			case may && err == nil:
				return true
			case !may && err != nil && domain.AsError(err).Code == domain.ErrStateConflict.Code:
				return false
			}
			fatal("%s: allowed %v, got %v", op, may, err)
			return false
		}
		switch r.IntN(6) {
		case 0:
			a, period := args{}, current.every
			if r.IntN(2) == 0 {
				period = every()
				a["period"] = period
			}
			anchor, moved := current.anchor, false
			if r.IntN(2) == 0 {
				d := around(30, 60)
				a["next_payment"] = ymd(d)
				if ymd(d) != next {
					anchor, moved = d, true
				}
			}
			if period != current.every && !moved && next != "" {
				anchor, _ = time.Parse("2006-01-02", next)
			}
			if do("sub_update", a, true) {
				b.reschedule(today(), anchor, period)
			}
		case 1:
			on := around(20, 60)
			may := !ended && (len(b.pauses) == 0 || !open && !on.Before(b.pauses[len(b.pauses)-1].to))
			if do("sub_pause", args{"on": ymd(on)}, may) {
				b.pauses = append(b.pauses, span{from: on})
			}
		case 2:
			on, a := around(20, 60), args{}
			a["on"] = ymd(on)
			var anchor time.Time
			if r.IntN(2) == 0 {
				anchor = around(0, 60)
				a["next_payment"] = ymd(anchor)
			}
			if !do("sub_resume", a, open || !b.ended.IsZero()) {
				break
			}
			// Z83: what an end left unpaid stays so, also with a pause on top.
			// S9: a pause not begun is gone, and the day stays the one asked.
			if open {
				if p := &b.pauses[len(b.pauses)-1]; p.from.Before(on) {
					p.to = on
				} else {
					b.pauses = b.pauses[:len(b.pauses)-1]
				}
			}
			if !b.ended.IsZero() && b.ended.Before(on) {
				b.pauses = append(b.pauses, span{b.ended, on})
				slices.SortStableFunc(b.pauses, func(x, y span) int { return x.to.Compare(y.to) })
			}
			b.ended = time.Time{}
			if !anchor.IsZero() {
				b.reschedule(on, anchor, current.every)
			}
		case 3:
			on := around(20, 120)
			if do("sub_end", args{"on": ymd(on)}, true) {
				b.ended = on
			}
		default:
			pass(r.IntN(46))
			log = append(log, ymd(today())+" passed")
			tick(w)
		}

		want := b.charged(beginning, beginning.AddDate(3, 0, -1))
		k := famtest.Do[subs.Calendar](w, "adam", "sub_calendar", args{"from": ymd(beginning), "to": ymd(beginning.AddDate(3, 0, -1))})
		var got []string
		for _, p := range k.Payments {
			got = append(got, p.Date.String())
		}
		if !slices.Equal(got, want) {
			fatal("calendar %v\nby days %v", got, want)
		}
		later := b.charged(today(), today().AddDate(5, 0, 0))
		s = famtest.Do[subs.Sub](w, "adam", "sub_get", args{"id": id})
		if shown := s.NextPayment; (shown == nil) != (len(later) == 0) || shown != nil && shown.String() != later[0] {
			fatal("next payment %v, by days %v", shown, later[:min(1, len(later))])
		}
		reminders(w, id, b, cancel, today(), now, fatal)
	}
}

// reminders: every waiting one belongs to a payment that will be made, and the
// nearest last day to cancel within a month has its own.
func reminders(w *famtest.World, id string, b book, cancel int, today, now time.Time, fatal func(string, ...any)) {
	w.T.Helper()
	rows, err := w.Pool.Query(ctx, `SELECT occurrence, key FROM notices WHERE object_id=$1 AND state='planned' AND key LIKE 'cancel%'`, id)
	w.Must(err)
	defer rows.Close()
	paid := b.charged(beginning, today.AddDate(5, 0, 0))
	planned := map[string]bool{}
	for rows.Next() {
		var day, key string
		w.Must(rows.Scan(&day, &key))
		planned[day+" "+key] = true
		d, err := time.Parse("2006-01-02", day)
		w.Must(err)
		if !slices.Contains(paid, ymd(d.AddDate(0, 0, cancel))) {
			fatal("a reminder of the last day %s, nothing is paid %d days later", day, cancel)
		}
	}
	w.Must(rows.Err())
	if b.paused(today) || !b.ended.IsZero() && !b.ended.After(today) {
		return
	}
	later := b.charged(today.AddDate(0, 0, cancel), today.AddDate(0, 0, cancel+31))
	if len(later) == 0 {
		return
	}
	d, err := time.Parse("2006-01-02", later[0])
	w.Must(err)
	last := d.AddDate(0, 0, -cancel)
	at := time.Date(last.Year(), last.Month(), last.Day(), 9, 0, 0, 0, famtest.Prague)
	if at.After(now.Add(time.Minute)) && !planned[ymd(last)+" cancel day"] {
		fatal("no reminder of the last day %s: %v", ymd(last), planned)
	}
}

// S9: taking back a pause that has not begun does not put off the payment the
// person names, and the cancelled pause stands in nobody's way.
func TestCancelledFuturePauseKeepsTheNamedPayment(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2027-02-15 10:00")
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly", "next_payment": "2027-02-28"})
	famtest.Do[subs.Sub](w, "adam", "sub_pause", args{"id": s.ID, "on": "2027-03-01"})
	s = famtest.Do[subs.Sub](w, "adam", "sub_resume", args{"id": s.ID, "next_payment": "2027-02-20"})
	if s.NextPayment == nil || s.NextPayment.String() != "2027-02-20" {
		t.Fatalf("next %v", s.NextPayment)
	}
	famtest.Do[subs.Sub](w, "adam", "sub_pause", args{"id": s.ID, "on": "2027-02-25"})
}

// The last day to cancel is measured to the schedule typed with it, also when
// another change had been arranged for a later day.
func TestCancelDayTypedWithANewScheduleCountsFromIt(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2027-02-01 10:00")
	s := famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly", "next_payment": "2027-02-05"})
	famtest.Do[subs.Sub](w, "adam", "sub_pause", args{"id": s.ID, "on": "2027-05-01"})
	famtest.Do[subs.Sub](w, "adam", "sub_resume", args{"id": s.ID, "on": "2027-04-01", "next_payment": "2027-04-10"})
	s = famtest.Do[subs.Sub](w, "adam", "sub_update", args{"id": s.ID, "next_payment": "2027-02-20", "cancel_by": "2027-02-18"})
	if s.NextPayment == nil || s.NextPayment.String() != "2027-02-20" || s.CancelBy == nil || s.CancelBy.String() != "2027-02-18" {
		t.Fatalf("next %v, cancel by %v", s.NextPayment, s.CancelBy)
	}
}
