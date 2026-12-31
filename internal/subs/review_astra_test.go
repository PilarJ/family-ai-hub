package subs_test

import (
	"slices"
	"testing"

	"familyhub/internal/famtest"
)

// Z3: a lead longer than the gap to the previous deadline still comes in time.
func TestMonthlyDeadlineThirtyDaysAhead(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[struct{ ID string }](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "monthly",
		"next_payment": "2027-01-31", "cancel_by": "2027-01-31", "remind_days": 30})
	want := "2027-02-28 cancel 2027-01-29 09:00 planned"
	if got := notices(w, s.ID); !slices.Contains(got, want) {
		t.Fatalf("no %q in %q", want, got)
	}
	w.SetClock("2027-01-29 09:00")
	tick(w)
	want = "2027-02-28 cancel 2027-01-29 09:00 sent"
	if got := notices(w, s.ID); !slices.Contains(got, want) {
		t.Fatalf("no %q in %q", want, got)
	}
}

func TestWeeklyDeadlineTenDaysAhead(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[struct{ ID string }](w, "adam", "sub_create", args{"service": "Služba", "amount": 100, "period": "weekly",
		"next_payment": "2027-01-18", "cancel_by": "2027-01-18", "remind_days": 10})
	for _, at := range []string{"2027-01-08 09:00", "2027-01-15 09:00", "2027-01-22 09:00", "2027-01-29 09:00", "2027-02-05 09:00",
		"2027-02-12 09:00", "2027-02-19 09:00"} {
		w.SetClock(at)
		tick(w)
		tick(w)
	}
	got := notices(w, s.ID)
	for _, row := range []string{"2027-01-18 cancel 2027-01-08 09:00 sent", "2027-01-25 cancel 2027-01-15 09:00 sent",
		"2027-03-01 cancel 2027-02-19 09:00 sent"} {
		if !slices.Contains(got, row) {
			t.Errorf("no %q in %q", row, got)
		}
	}
	// Replanning again and again stores each once.
	seen := map[string]bool{}
	for _, row := range got {
		if seen[row] {
			t.Errorf("twice: %s", row)
		}
		seen[row] = true
	}
}
