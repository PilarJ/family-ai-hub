package calendar_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), calendar.Ops())
)

type args = famtest.Args

func create(w *famtest.World, who string, a args) calendar.Saved {
	w.T.Helper()
	return famtest.Do[calendar.Saved](w, who, "event_create", a)
}

func list(w *famtest.World, who, from string, days int) []calendar.Event {
	w.T.Helper()
	return famtest.Do[calendar.List](w, who, "event_list", args{"from": from, "days": days}).Items
}

func starts(items []calendar.Event) []string {
	out := []string{}
	for _, e := range items {
		out = append(out, e.Start+" "+e.Title)
	}
	return out
}

func tick(w *famtest.World) {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func TestAllDayAndClockChanges(t *testing.T) {
	w := famtest.New(t, catalog)
	// A holiday stays on its day, also with another zone.
	create(w, "adam", args{"title": "Svátek", "start": "2027-07-05", "space": "family", "time_zone": "Pacific/Auckland"})
	trip := create(w, "adam", args{"title": "Výlet", "start": "2027-03-27", "end": "2027-03-29", "space": "family"})
	if !trip.AllDay || trip.Start != "2027-03-27" || trip.End != "2027-03-29" || trip.StartAt != nil {
		t.Fatalf("all day: %+v", trip.Event)
	}
	if got := starts(list(w, "bara", "2027-07-05", 1)); !slices.Equal(got, []string{"2027-07-05 Svátek"}) {
		t.Errorf("holiday: %v", got)
	}
	if got := list(w, "bara", "2027-07-04", 1); len(got) != 0 {
		t.Errorf("shifted: %v", starts(got))
	}
	// A weekly lesson keeps its wall time over both changes.
	create(w, "adam", args{"title": "Trénink", "start": "2027-03-21T17:00", "end": "2027-03-21T18:00", "space": "family",
		"repeat": args{"freq": "weekly"}})
	got := list(w, "adam", "2027-03-21", 8)
	var utc []string
	for _, e := range got {
		if e.Title == "Trénink" {
			utc = append(utc, e.Start+"/"+e.StartAt.Format("15:04Z"))
		}
	}
	if !slices.Equal(utc, []string{"2027-03-21T17:00/16:00Z", "2027-03-28T17:00/15:00Z"}) {
		t.Errorf("spring: %v", utc)
	}
	autumn := list(w, "adam", "2027-10-31", 1)
	if len(autumn) != 1 || autumn[0].Start != "2027-10-31T17:00" || autumn[0].StartAt.Format("15:04Z") != "16:00Z" {
		t.Errorf("autumn: %+v", starts(autumn))
	}
}

func TestSeriesScopes(t *testing.T) {
	w := famtest.New(t, catalog)
	s := create(w, "adam", args{"title": "Kroužek", "start": "2027-01-04T16:00", "space": "family", "repeat": args{"freq": "weekly"}})
	// One occurrence moves.
	one := famtest.Do[calendar.Saved](w, "bara", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "start": "2027-01-12T17:00"})
	if one.SeriesID != s.ID || one.ID == s.ID {
		t.Fatalf("override: %+v", one.Event)
	}
	w.Refused("adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "all", "title": "staré"}, domain.ErrVersionConflict)
	want := []string{"2027-01-04T16:00 Kroužek", "2027-01-12T17:00 Kroužek", "2027-01-18T16:00 Kroužek"}
	if got := starts(list(w, "adam", "2027-01-04", 15)); !slices.Equal(got, want) {
		t.Fatalf("moved: %v", got)
	}
	// One is cancelled, then the series changes from a later one.
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": s.ID, "scope": "this", "occurrence": "2027-01-18T16:00"})
	cur := famtest.Do[calendar.Saved](w, "adam", "event_get", args{"id": s.ID})
	next := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": cur.Version, "scope": "future",
		"occurrence": "2027-02-01T16:00", "title": "Kroužek nově"})
	want = []string{"2027-01-04T16:00 Kroužek", "2027-01-12T17:00 Kroužek", "2027-01-25T16:00 Kroužek", "2027-02-01T16:00 Kroužek nově", "2027-02-08T16:00 Kroužek nově"}
	if got := starts(list(w, "adam", "2027-01-04", 36)); !slices.Equal(got, want) {
		t.Fatalf("split: %v", got)
	}
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": next.ID, "scope": "all"})
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": one.ID})
	want = []string{"2027-01-04T16:00 Kroužek", "2027-01-25T16:00 Kroužek"}
	if got := starts(list(w, "adam", "2027-01-04", 36)); !slices.Equal(got, want) {
		t.Fatalf("cancelled: %v", got)
	}
}

func TestWhoSeesAndWrites(t *testing.T) {
	w := famtest.New(t, catalog)
	fam := create(w, "adam", args{"title": "Oslava", "start": "2026-12-31T18:00", "space": "family", "people": []string{"dite"}, "pickup": "bara"})
	create(w, "adam", args{"title": "Lékař", "start": "2026-12-31T08:00"})
	if got := starts(list(w, "bara", "2026-12-31", 1)); !slices.Equal(got, []string{"2026-12-31T18:00 Oslava"}) {
		t.Errorf("bara: %v", got)
	}
	if got := list(w, "cizi", "2026-12-31", 1); len(got) != 0 {
		t.Errorf("outsider: %v", starts(got))
	}
	w.Refused("cizi", "event_get", args{"id": fam.ID}, domain.ErrNotFound)
	w.Refused("cizi", "event_create", args{"title": "x", "start": "2027-01-01", "calendar": fam.CalendarID}, domain.ErrNotFound)
	w.Refused("dite", "event_update", args{"id": fam.ID, "version": fam.Version, "title": "x"}, domain.ErrForbidden)
	w.Refused("dite", "event_create", args{"title": "x", "start": "2027-01-01", "space": "family"}, domain.ErrForbidden)
	create(w, "dite", args{"title": "Moje", "start": "2027-01-01"})
	if got := list(w, "panel", "2026-12-31", 1); len(got) != 0 {
		t.Errorf("panel before publication: %v", starts(got))
	}
	w.Publish("panel", domain.ModCalendar)
	if got := starts(list(w, "panel", "2026-12-31", 1)); !slices.Equal(got, []string{"2026-12-31T18:00 Oslava"}) {
		t.Errorf("panel: %v", got)
	}
	w.Refused("panel", "event_create", args{"title": "x", "start": "2027-01-01"}, domain.ErrForbidden)
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": fam.ID, "version": fam.Version, "quiet": true})
	if got := list(w, "panel", "2026-12-31", 1); len(got) != 0 {
		t.Errorf("quiet on panel: %v", starts(got))
	}
}

func TestConflictsAgendaAndRepeatedRequest(t *testing.T) {
	w := famtest.New(t, catalog)
	in := args{"title": "Zubař", "start": "2026-12-31T10:00", "space": "family", "people": []string{"dite"}, "request_id": "a"}
	a := create(w, "adam", in)
	if again := create(w, "adam", in); again.ID != a.ID {
		t.Error("repeated request made another event")
	}
	b := create(w, "bara", args{"title": "Plavání", "start": "2026-12-31T10:30", "space": "family", "people": []string{"dite"}})
	if len(b.Conflicts) != 1 || b.Conflicts[0].ID != a.ID {
		t.Errorf("conflicts: %+v", b.Conflicts)
	}
	other := create(w, "bara", args{"title": "Jiný člověk", "start": "2026-12-31T10:30", "space": "family", "people": []string{"bara"}})
	if len(other.Conflicts) != 0 {
		t.Errorf("conflicts of others: %+v", other.Conflicts)
	}
	day := famtest.Do[agenda.Day](w, "adam", "agenda_get", args{"date": "2026-12-31"})
	if len(day.Events) != 3 || day.Events[0].End == nil {
		t.Errorf("agenda: %+v", day.Events)
	}
}

func TestBlockedTimeAndReminders(t *testing.T) {
	w := famtest.New(t, catalog)
	task := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Daně", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": task.ID, "remind_before": []int{0, 60}})
	if ev.Title != "Daně" || ev.Start != "2027-01-02T10:00" || ev.End != "2027-01-02T11:00" || ev.TodoID != task.ID || ev.Visibility != "jen vy" {
		t.Fatalf("blocked: %+v", ev.Event)
	}
	w.Refused("adam", "event_create", args{"todo_id": task.ID}, domain.ErrStateConflict)
	moved := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "start": "2027-01-03T10:00"})
	if !strings.Contains(moved.Hint, "zůstal") {
		t.Errorf("hint: %q", moved.Hint)
	}
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": task.ID})
	if !got.DueAt.Equal(famtest.Local(t, "2027-01-02 10:00")) {
		t.Errorf("task moved without asking: %v", got.DueAt)
	}
	both := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": moved.Version, "start": "2027-01-04T10:00", "move_task": true})
	got = famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": task.ID})
	if !got.DueAt.Equal(famtest.Local(t, "2027-01-04 10:00")) || both.Hint == "" {
		t.Errorf("move_task: %v %q", got.DueAt, both.Hint)
	}
	// The task moves and asks for the event to follow.
	up := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": task.ID, "version": got.Version, "due": "2027-01-05T10:00"})
	if !strings.Contains(up.Hint, "zůstal") {
		t.Errorf("task hint: %q", up.Hint)
	}
	up = famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": task.ID, "version": up.Version, "due": "2027-01-06T10:00", "move_event": true})
	cur := famtest.Do[calendar.Saved](w, "adam", "event_get", args{"id": ev.ID})
	if cur.Start != "2027-01-06T10:00" {
		t.Errorf("move_event: %s %q", cur.Start, up.Hint)
	}
	// At the same moment only the task speaks.
	w.SetClock("2027-01-06 09:00")
	tick(w)
	w.SetClock("2027-01-06 10:00")
	tick(w)
	titles := []string{}
	for _, i := range famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items {
		titles = append(titles, i.Title)
	}
	if len(titles) != 2 {
		t.Errorf("an hour before from the event, the moment from the task only: %v", titles)
	}
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": ev.ID})
	got = famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": task.ID})
	if got.Status != todo.Open {
		t.Errorf("task after cancel: %s", got.Status)
	}
	create(w, "adam", args{"todo_id": task.ID, "start": "2027-01-07T10:00"}) // free again
}

func TestPreparationAndRevokedRecipient(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Výlet se školou", "start": "2027-01-02", "space": "family", "people": []string{"bara"}, "prepare": true})
	prep := func() []todo.Todo {
		return famtest.Do[todo.List](w, "bara", "todo_list", args{"about": ev.ID}).Items
	}
	if p := prep(); len(p) != 1 || p[0].DueDate.String() != "2027-01-01" || p[0].Title != "Příprava: Výlet se školou" {
		t.Fatalf("preparation: %+v", p)
	}
	tick(w)
	if p := prep(); len(p) != 1 {
		t.Fatalf("doubled: %d", len(p))
	}
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": ev.ID})
	if p := prep(); len(p) != 0 {
		t.Fatalf("after cancel: %+v", p)
	}
	create(w, "adam", args{"title": "Schůzka", "start": "2026-12-30T20:00", "space": "family", "people": []string{"bara"}, "remind_before": []int{30}})
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE space_id=$1 AND principal_id=$2`, w.Spaces["family"], w.IDs["bara"].Principal.ID)
	w.Must(err)
	w.SetClock("2026-12-30 19:30")
	tick(w)
	var state string
	w.Must(w.Pool.QueryRow(ctx, `SELECT state FROM notices WHERE principal_id=$1 AND kind='event'`, w.IDs["bara"].Principal.ID).Scan(&state))
	if state != "cancelled" {
		t.Errorf("reminder after revocation: %s", state)
	}
}
