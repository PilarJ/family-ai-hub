package pets_test

import (
	"strings"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

// A meal reported as left out and given after all says who fed, when and what
// they noted. The earlier claim stays only in the history of the record.
func TestGivenAfterAllIsNotTheSkipsTime(t *testing.T) {
	for _, way := range []string{"todo_complete", "pet_log"} {
		t.Run(way, func(t *testing.T) {
			w := famtest.New(t, catalog)
			rex(w)
			w.SetClock("2026-12-30 12:00")
			claim := feed(w, "bara", args{"state": "skipped", "note": "dostane až zítra"})
			famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
				"repeat": args{"freq": "daily"}})
			w.SetClock("2026-12-30 18:00")
			w.Advance(12345 * time.Millisecond)
			if way == "todo_complete" {
				famtest.Do[todo.Todo](w, "adam", "todo_complete", args{"id": openTasks(w)[0].ID})
			} else if got := feed(w, "adam", nil); got.Existing || !strings.Contains(got.Text(), "Adam") {
				t.Fatalf("%+v %s", got, got.Text())
			}
			got := dinner(w, "adam")
			if got.State != pets.Done || got.Who != "Adam" || !strings.Contains(got.When, "18:00") || strings.Contains(says(w), "zítra") {
				t.Fatalf("%+v %s", got, says(w))
			}
			records := dinner(w, "adam").Records
			if len(records) != 1 || records[0].ID != claim.ID || records[0].Note != "" {
				t.Fatalf("%+v", records)
			}
			kept := count(w, `SELECT count(*) FROM object_events WHERE object_id=$1 AND action='given' AND detail->>'was'='skipped'
				AND detail->>'note'='dostane až zítra' AND (detail->>'at')::timestamptz=$2`, claim.ID,
				time.Date(2026, 12, 30, 11, 0, 0, 0, time.UTC))
			if kept != 1 {
				t.Fatal("the earlier claim is gone")
			}
		})
	}
}
