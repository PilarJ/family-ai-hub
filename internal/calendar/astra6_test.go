package calendar_test

import (
	"strings"
	"testing"

	"familyhub/internal/calendar"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Z89: the task can be asked to follow afterwards, with nothing else changed.
func TestMoveTaskAfterwards(t *testing.T) {
	for _, when := range []struct{ start, next string }{
		{"2027-01-02T10:00", "2027-01-03T10:00"},
		{"2027-01-02", "2027-01-03"},
	} {
		w := famtest.New(t, catalog)
		task := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Daně", "due": when.start})
		ev := create(w, "adam", args{"todo_id": task.ID})
		moved := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "start": when.next})
		due := func() todo.Saved { return famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": task.ID}) }
		asked := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": moved.Version, "move_task": true})
		if got := due(); got.Due != famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Vzor", "due": when.next}).Due || asked.Hint == "" {
			t.Errorf("%s: %q, hint %q", when.next, got.Due, asked.Hint)
		}
		// Where the two agree there is nothing to move and nothing to say.
		before := due()
		again := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": asked.Version, "move_task": true})
		if after := due(); after.Version != before.Version || again.Hint != "" {
			t.Errorf("%s: written again: version %d -> %d, %q", when.next, before.Version, after.Version, again.Hint)
		}
	}
}

// Z90: the version of one changed occurrence says nothing about its series, so
// it does not let anybody rewrite the series.
func TestSeriesNotWrittenByOccurrenceVersion(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Trénink", "start": "2027-01-07T17:00", "space": "family",
		"repeat": args{"freq": "weekly", "count": 4}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version,
		"scope": "this", "occurrence": "2027-01-14T17:00", "place": "Hala"})
	series := famtest.Do[calendar.Event](w, "bara", "event_get", args{"id": ev.ID})
	famtest.Do[calendar.Saved](w, "bara", "event_update", args{"id": ev.ID, "version": series.Version, "scope": "all", "title": "Koncert"})
	for _, scope := range []string{"all", "future"} {
		w.Refused("adam", "event_update", args{"id": one.ID, "version": one.Version, "scope": scope, "title": "Přepis"}, domain.ErrVersionConflict)
		w.Refused("adam", "event_cancel", args{"id": one.ID, "version": one.Version, "scope": scope}, domain.ErrVersionConflict)
	}
	_, err := famtest.Try[calendar.Saved](w, "adam", "event_update", args{"id": one.ID, "version": one.Version, "scope": "all", "title": "Přepis"})
	if err == nil || !strings.Contains(domain.AsError(err).Message, ev.ID) {
		t.Errorf("does not say what to change instead: %v", err)
	}
	for _, e := range list(w, "adam", "2027-01-07", 30) {
		if e.Title == "Přepis" || e.Status != calendar.Active {
			t.Errorf("written over: %s %s %s", e.Start, e.Title, e.Status)
		}
	}
	// The occurrence itself and the series by its own version go on as before.
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": one.ID, "version": one.Version, "note": "s sebou míč"})
	series = famtest.Do[calendar.Event](w, "adam", "event_get", args{"id": ev.ID})
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": series.Version,
		"scope": "future", "occurrence": "2027-01-21T17:00", "title": "Zápas"})
}
