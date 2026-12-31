package subs

import (
	"fmt"
	"testing"

	"familyhub/internal/recur"
)

// Z83, S9: in every order of pauses, ends, resumes and changes of the schedule
// the paid days are those a walk day by day says. The walk keeps flags and an
// anchor per day and shares nothing with the pauses and eras of the Hub.
func TestPausesAndEndsInEveryOrder(t *testing.T) {
	const days, step = 16, 5
	first := recur.Date{Year: 2027, Month: 1, Day: 1}
	at := func(i int) recur.Date { return first.AddDays(i) }

	type model struct {
		unpaid      [days]bool
		anchor      [days]int // of the schedule that holds on the day
		open, ended int       // -1 = none
		closed      int       // the latest end of a pause or of a gap after an end
		now, since  int       // the latest anchor and the day it holds from
	}
	paid := func(m *model, i int) bool {
		return i >= m.anchor[i] && (i-m.anchor[i])%step == 0 &&
			!m.unpaid[i] && (m.open < 0 || i < m.open) && (m.ended < 0 || i < m.ended)
	}
	// reschedule: the new anchor holds from the day of the change on. While
	// nothing was paid yet there is nothing to keep and it replaces the latest.
	reschedule := func(m *model, day, anchor int) {
		if anchor == m.now {
			return
		}
		from := min(day, m.since)
		for i := range day {
			if paid(m, i) {
				from = day
				break
			}
		}
		for i := from; i < days; i++ {
			m.anchor[i] = anchor
		}
		m.now, m.since = anchor, from
	}
	anchors := []int{0, 2, 8}
	var walk func(s Sub, m model, depth int, log string)
	walk = func(s Sub, m model, depth int, log string) {
		for i := range days {
			if got, want := len(s.between(at(i), at(i))) == 1, paid(&m, i); got != want {
				t.Fatalf("%s: day %d paid %v, by days %v (pauses %+v, ended %v, history %+v, anchor %v)",
					log, i, got, want, s.pauses, s.ended, s.history, s.anchor)
			}
		}
		if depth == 0 {
			return
		}
		for _, day := range []int{1, 5, 9} {
			// Pause: what the operation allows on top of an end lying ahead.
			if n := len(s.pauses); m.open < 0 && day >= m.closed && !(n > 0 && (s.pauses[n-1].To.IsZero() || at(day).Before(s.pauses[n-1].To))) {
				next, then := s, m
				next.pauses = append(next.pauses[:n:n], pause{From: at(day)})
				then.open = day
				walk(next, then, depth-1, log+fmt.Sprintf(" pause %d", day))
			}
			next, then := s, m
			next.ended, then.ended = at(day), day
			walk(next, then, depth-1, log+fmt.Sprintf(" end %d", day))
			for _, anchor := range anchors {
				next, then = s, m
				next.anchor = at(anchor)
				next.keepPast(s, at(day))
				reschedule(&then, day, anchor)
				walk(next, then, depth-1, log+fmt.Sprintf(" update %d anchor %d", day, anchor))
			}
			if m.open < 0 && m.ended < 0 {
				continue
			}
			for _, anchor := range append([]int{-1}, anchors...) {
				next, then = s, m
				var payment recur.Date
				if anchor >= 0 {
					payment = at(anchor)
				}
				next.resume(at(day), payment)
				for i := range days {
					if m.open >= 0 && i >= m.open && i < day || m.ended >= 0 && i >= m.ended && i < day {
						then.unpaid[i] = true
					}
				}
				// A pause that had not begun leaves no trace.
				if m.open >= 0 && m.open < day {
					then.closed = max(then.closed, day)
				}
				if m.ended >= 0 && m.ended < day {
					then.closed = max(then.closed, day)
				}
				then.open, then.ended = -1, -1
				if anchor >= 0 {
					reschedule(&then, day, anchor)
				}
				walk(next, then, depth-1, log+fmt.Sprintf(" resume %d anchor %d", day, anchor))
			}
		}
	}
	s := Sub{anchor: first, every: recur.Interval{Days: step}, prices: []price{{}}}
	walk(s, model{open: -1, ended: -1}, 4, "")
}
