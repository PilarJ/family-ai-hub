package subs_test

// Findings of the second whole-project review.

import (
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/subs"
)

// Z34: the reminder of a later term, which the Hub was not running to plan, is
// made up after the outage.
func TestReminderOfATermMissedByAnOutage(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[subs.Sub](w, "adam", "sub_create", args{"service": "Pojištění", "amount": 1200, "period": "monthly",
		"next_payment": "2027-02-01", "cancel_by": "2027-01-28", "remind_days": 3})
	tick(w)
	// Off from before the next term could be planned until just after its day.
	w.SetClock("2027-05-26 10:00")
	tick(w)
	tick(w)
	var missed int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE state IN ('sent','missed') AND occurrence LIKE '2027-05-%'`).Scan(&missed))
	if missed == 0 {
		t.Error("the reminder of May is nowhere")
	}
}
