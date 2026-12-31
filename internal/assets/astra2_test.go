package assets_test

// Findings of the second whole-project review.

import (
	"testing"

	"familyhub/internal/famtest"
)

// Z34: a task the Hub could make only after the hour of its reminder, being off,
// is still reminded of.
func TestTaskMadeAfterAnOutageIsReminded(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2027-02-10", "lead_days": 3})
	job(w)
	w.SetClock("2027-02-12 10:00")
	job(w)
	job(w)
	var told int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE kind='todo' AND principal_id=$1 AND state IN ('sent','missed')`,
		w.IDs["adam"].Principal.ID).Scan(&told))
	if len(todos(w)) != 1 || told != 1 {
		t.Errorf("%d tasks, %d reminders", len(todos(w)), told)
	}
}
