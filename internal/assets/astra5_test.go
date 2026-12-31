package assets_test

import (
	"maps"
	"slices"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/famtest"
)

// Z74: a task moved to another day, to none, or one that is not open any more
// does not hide the term of maintenance; a task of the same day does.
func TestAMovedTaskDoesNotHideTheTerm(t *testing.T) {
	const plain, apart = "brzdy – Modrá Octavia", "brzdy – Modrá Octavia (termín údržby)"
	for _, c := range []struct {
		name  string
		op    string
		args  args
		at    string
		lines []string
	}{
		{"as the Hub made it", "", nil, "2027-03-01", []string{plain}},
		{"waiting since its day", "", nil, "2027-03-10", []string{plain}},
		{"moved later", "todo_update", args{"due": "2027-03-15"}, "2027-03-01", []string{apart}},
		{"moved later, seen on that day", "todo_update", args{"due": "2027-03-15"}, "2027-03-15", []string{plain, apart}},
		{"moved and overdue", "todo_update", args{"due": "2027-03-05"}, "2027-03-10", []string{plain, apart}},
		{"an hour of the same day", "todo_update", args{"due": "2027-03-01T17:00"}, "2027-03-01", []string{plain}},
		{"the term taken off", "todo_update", args{"due": ""}, "2027-03-01", []string{plain}},
		{"skipped", "todo_skip", args{}, "2027-03-01", []string{plain}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			blue, _ := cars(w)
			plan(w, args{"asset": blue.ID, "work": "brzdy", "next_date": "2027-03-01", "lead_days": 90})
			task := todos(w)[0]
			if c.op != "" {
				in := args{"id": task.ID}
				maps.Copy(in, c.args)
				if c.op == "todo_update" {
					in["version"] = task.Version
				}
				famtest.Do[any](w, "adam", c.op, in)
			}
			w.SetClock(c.at + " 10:00")
			var got []string
			day := famtest.Do[agenda.Day](w, "adam", "agenda_get", args{"days": 1})
			for _, list := range [][]agenda.Item{day.Mine, day.Unassigned, day.Overdue, day.Others, day.Notices} {
				for _, it := range list {
					got = append(got, it.Title)
				}
			}
			slices.Sort(got)
			// A moved task keeps its title; the term beside it says what it is.
			if !slices.Equal(got, c.lines) {
				t.Errorf("agenda %v, want %v", got, c.lines)
			}
		})
	}
}
