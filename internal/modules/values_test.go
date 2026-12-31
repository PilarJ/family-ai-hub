package modules_test

import (
	"context"
	"testing"

	"familyhub/internal/famtest"
	"familyhub/internal/kids"
	"familyhub/internal/modules"
	"familyhub/internal/pets"
)

// The fields are there also with the right values: the record that was written,
// as it is stored now.
func TestWritingAnswersNameWhatWasStored(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	stored := func(what, id string, version int, visibility, seen string) {
		t.Helper()
		var have int
		w.Must(w.Pool.QueryRow(context.Background(), `SELECT version FROM objects WHERE id=$1`, id).Scan(&have))
		if have != version || visibility != seen {
			t.Errorf("%s: %s version %d (stored %d), seen by %q", what, id, version, have, visibility)
		}
	}
	rex := famtest.Do[pets.Card](w, "adam", "pet_create", args{"name": "Rex", "species": "pes"})
	logged := famtest.Do[pets.Logged](w, "adam", "pet_log", args{"pet": rex.ID, "type": "feeding", "part": "evening"})
	stored("pet_log", logged.ID, logged.Version, logged.Visibility, "celá rodina")
	removed := famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": logged.ID})
	stored("pet_log_remove", removed.ID, removed.Version, removed.Visibility, "celá rodina")

	chore := famtest.Do[kids.Chores](w, "adam", "kids_chore_create",
		args{"title": "Koš", "icon": "trash", "children": []string{"dite"}, "points": 2, "due": "2026-12-30"}).Items[0]
	task := famtest.Do[kids.Board](w, "dite", "kids_board", nil).Children[0].Chores[0].TaskID
	ticked := famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": task})
	stored("kids_done", ticked.ID, ticked.Version, ticked.Visibility, "celá rodina")
	if ticked.ID != chore.ID {
		t.Errorf("kids_done names %s, not the chore", ticked.ID)
	}

	// The chore gave two points; each adjustment answers with the new balance.
	for _, step := range []struct {
		delta, balance int
		line           string
	}{{5, 7, "5 oprava"}, {-1, 6, "-1 oprava"}} {
		got := famtest.Do[kids.Adjusted](w, "adam", "kids_points_adjust", args{"child": "dite", "delta": step.delta, "reason": "oprava"})
		var line string
		w.Must(w.Pool.QueryRow(context.Background(), `SELECT delta::text||' '||label FROM kids_points WHERE id=$1::bigint`, got.ID).Scan(&line))
		if line != step.line || got.Version != 1 || got.Visibility != "rodiče a dítě" {
			t.Errorf("kids_points_adjust: line %s is %q, version %d, seen by %q", got.ID, line, got.Version, got.Visibility)
		}
		if got.Balance != step.balance || len(got.Items) == 0 || got.Items[0].Delta != step.delta {
			t.Errorf("kids_points_adjust: balance %d, want %d: %+v", got.Balance, step.balance, got)
		}
	}
}
