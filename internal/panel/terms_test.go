package panel_test

import (
	"fmt"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/modules"
	"familyhub/internal/panel"
	"familyhub/internal/todo"
)

// The calendar of the panel gets every occurrence of a repeated task, not only
// the next one the list to tick shows, and nothing that was not published.
func TestTermsHaveEveryOccurrence(t *testing.T) {
	w := famtest.New(t, modules.Catalog) // 30 December 2026, 19:00
	w.Publish("panel", domain.ModTodo)
	daily := args{"freq": "daily"}
	task(w, "adam", "Pes", "2026-12-31", "family", "repeat", daily)
	task(w, "adam", "Léky", "2026-12-31T08:00", "family", "repeat", daily)
	task(w, "adam", "Pas", "2027-12-01", "family")
	task(w, "adam", "Dluh", "2026-12-30", "family")
	task(w, "adam", "Bez termínu", "", "family")
	task(w, "adam", "Tajný dárek", "2026-12-31", "private:adam", "repeat", daily)
	task(w, "adam", "Citlivé", "2026-12-31", "family", "repeat", daily, "quiet", true)
	done := task(w, "adam", "Hotovo", "2026-12-31", "family")
	famtest.Do[todo.Todo](w, "adam", "todo_complete", args{"id": done.ID, "version": done.Version})

	s := read(w)
	if len(s.Tasks.Items) != 5 {
		t.Fatalf("the list to tick: %s", text(t, s.Tasks.Items))
	}
	count := map[string]int{}
	for _, x := range s.Tasks.Terms {
		count[x.Title]++
	}
	if count["Pes"] < 60 || count["Léky"] != count["Pes"] || count["Pas"] != 1 || count["Dluh"] != 1 || len(count) != 4 || s.Tasks.TermsUntil != "" {
		t.Fatalf("%v until %q", count, s.Tasks.TermsUntil)
	}
}

// Beyond the limit the answer says from which day it is not whole.
func TestTermsSayWhereTheyAreCut(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModTodo)
	for i := range 17 {
		task(w, "adam", fmt.Sprintf("Denní %d", i), "2026-12-31", "family", "repeat", args{"freq": "daily"})
	}
	s := read(w)
	if len(s.Tasks.Terms) > panel.MaxTerms || s.Tasks.TermsUntil == "" {
		t.Fatalf("%d until %q", len(s.Tasks.Terms), s.Tasks.TermsUntil)
	}
	last := s.Tasks.Terms[len(s.Tasks.Terms)-1].DueDate
	if strings.Compare(last, s.Tasks.TermsUntil) > 0 {
		t.Fatalf("%s after %s", last, s.Tasks.TermsUntil)
	}
}
