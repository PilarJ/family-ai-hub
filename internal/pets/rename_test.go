package pets_test

import (
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

// What the plans and terms made of an animal follows a change of its name and
// of its being sensitive; the times stay.
func TestTasksFollowTheAnimalsNameAndSensitivity(t *testing.T) {
	w, task := planned(t)
	famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"pet": "Rex", "label": "očkování", "date": "2027-03-01", "remind_days": 7})
	x := task()
	famtest.Do[todo.Todo](w, "adam", "todo_update", args{"id": x.ID, "version": x.Version, "due": "2026-12-30T19:30"})
	card := famtest.Do[pets.Card](w, "adam", "pet_get", args{"id": famtest.Do[pets.Status](w, "adam", "pet_status", args{"pet": "Rex"}).PetID})
	card = famtest.Do[pets.Card](w, "adam", "pet_update", args{"id": card.ID, "version": card.Version, "name": "Rexík", "quiet": true})
	if p := card.Plans; len(p) != 1 || p[0].Title != "večeře – Rexík" {
		t.Fatalf("plans: %+v", p)
	}
	seen := 0
	for _, x := range openTasks(w) {
		if !x.Quiet || x.Title != "večeře – Rexík" && x.Title != "očkování – Rexík" {
			t.Errorf("%s quiet=%v", x.Title, x.Quiet)
		}
		seen++
	}
	if got := task(); seen < 2 || got.DueAt == nil || got.DueAt.In(famtest.Prague).Format("15:04") != "19:30" {
		t.Fatalf("%d tasks, %+v", seen, got.DueAt)
	}
}
