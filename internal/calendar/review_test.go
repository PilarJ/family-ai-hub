package calendar_test

// Findings of the second review of M6–M15: S1, S2, S3, S6, S12, S13 and S14.

import (
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/calendar"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

func get(w *famtest.World, who, id string) calendar.Saved {
	w.T.Helper()
	return famtest.Do[calendar.Saved](w, who, "event_get", args{"id": id})
}

func task(w *famtest.World, who string, a args) todo.Saved {
	w.T.Helper()
	return famtest.Do[todo.Saved](w, who, "todo_create", a)
}

func TestBlockedTimeKeepsThePrivateTaskPrivate(t *testing.T) {
	w := famtest.New(t, catalog)
	secret := task(w, "adam", args{"title": "Dárek", "due": "2027-01-02T10:00"})
	// Neither the title nor the term go where more people see.
	w.Refused("adam", "event_create", args{"todo_id": secret.ID, "space": "family"}, domain.ErrInvalid)
	w.Refused("adam", "event_create", args{"todo_id": secret.ID, "space": "family", "title": "Obsazeno"}, domain.ErrInvalid)
	w.Refused("adam", "event_create", args{"todo_id": secret.ID, "space": "family", "start": "2027-01-02T10:00"}, domain.ErrInvalid)
	ev := create(w, "adam", args{"todo_id": secret.ID, "space": "family", "title": "Obsazeno", "start": "2027-01-02T12:00"})
	if ev.TodoID != secret.ID {
		t.Errorf("author: %q", ev.TodoID)
	}
	if got := get(w, "bara", ev.ID); got.TodoID != "" {
		t.Errorf("other reader sees the task: %q", got.TodoID)
	}
	if got := list(w, "bara", "2027-01-02", 1); len(got) != 1 || got[0].TodoID != "" {
		t.Errorf("list: %+v", got)
	}

	// A private block of a family task does not leak its id in the refusal.
	shared := task(w, "adam", args{"title": "Nákup", "space": "family", "due": "2027-01-03T10:00"})
	mine := create(w, "adam", args{"todo_id": shared.ID, "space": "private"})
	_, err := famtest.Try[calendar.Saved](w, "bara", "event_create", args{"todo_id": shared.ID})
	if err == nil || domain.AsError(err).Code != domain.ErrStateConflict.Code || strings.Contains(domain.AsError(err).Message, mine.ID) {
		t.Errorf("refusal: %v", err)
	}
}

func TestSensitivityFollowsCalendarAndSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	cal := famtest.Do[calendar.Calendar](w, "adam", "calendar_create", args{"name": "Zdraví", "space": "family"})
	ev := create(w, "adam", args{"title": "Lékař", "calendar": cal.ID, "start": "2027-01-02T10:00", "prepare": true, "people": []string{"bara"}})
	prep := func(id string) []todo.Todo {
		return famtest.Do[todo.List](w, "adam", "todo_list", args{"about": id}).Items
	}
	if p := prep(ev.ID); len(p) != 1 || p[0].Quiet {
		t.Fatalf("before: %+v", p)
	}
	famtest.Do[calendar.Calendar](w, "adam", "calendar_update", args{"id": cal.ID, "version": cal.Version, "quiet": true})
	if p := prep(ev.ID); len(p) != 1 || !p[0].Quiet {
		t.Errorf("existing preparation: %+v", p)
	}
	later := create(w, "adam", args{"title": "Zubař", "calendar": cal.ID, "start": "2027-01-03T10:00", "prepare": true})
	if p := prep(later.ID); len(p) != 1 || !p[0].Quiet {
		t.Errorf("new preparation: %+v", p)
	}

	// A series marked later hides what was moved before.
	s := create(w, "adam", args{"title": "Terapie", "space": "family", "start": "2027-01-04T16:00", "repeat": args{"freq": "weekly"}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "start": "2027-01-12T17:00"})
	cur := get(w, "adam", s.ID)
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": cur.Version, "scope": "all", "quiet": true})
	moved := get(w, "adam", one.ID)
	if !moved.Quiet {
		t.Error("moved occurrence stays visible")
	}
	// Nor can it be made less sensitive than its series.
	famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": one.ID, "version": moved.Version, "quiet": false})
	if !get(w, "adam", one.ID).Quiet {
		t.Error("occurrence unmarked inside a sensitive series")
	}
}

// only is the identity restricted to some operations.
func only(w *famtest.World, name string, tools ...string) {
	id := *w.IDs[name]
	id.Principal.AllowedTools = tools
	w.IDs[name] = &id
}

func TestMovingTheOtherSideNeedsItsOwnRight(t *testing.T) {
	w := famtest.New(t, catalog)
	tk := task(w, "adam", args{"title": "Úklid", "space": "family", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": tk.ID})
	full := w.IDs["adam"]

	only(w, "adam", "event_get", "event_update", "todo_get")
	got := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version,
		"start": "2027-01-03T10:00", "move_task": true})
	if !strings.Contains(got.Hint, "zůstal") {
		t.Errorf("hint: %q", got.Hint)
	}
	w.IDs["adam"] = full
	cur := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": tk.ID})
	if !cur.DueAt.Equal(famtest.Local(t, "2027-01-02 10:00")) {
		t.Errorf("task moved without todo_update: %v", cur.DueAt)
	}

	only(w, "adam", "todo_get", "todo_update", "event_get")
	up := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": tk.ID, "version": cur.Version,
		"due": "2027-01-05T10:00", "move_event": true})
	if !strings.Contains(up.Hint, "zůstal") {
		t.Errorf("task hint: %q", up.Hint)
	}
	w.IDs["adam"] = full
	if e := get(w, "adam", ev.ID); e.Start != "2027-01-03T10:00" {
		t.Errorf("event moved without event_update: %s", e.Start)
	}
}

// holdAndCheck holds the record that has to be locked first, starts the
// operation and, while it waits, expects the other record to be still free.
func holdAndCheck(w *famtest.World, first, second string, op func() error) {
	w.T.Helper()
	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	w.Must(tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM objects WHERE id=$1 FOR UPDATE`, first).Scan(&pid))
	done := make(chan error, 1)
	go func() { done <- op() }()
	waitBlocked(w, pid)
	_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE NOWAIT`, second)
	if err != nil {
		w.T.Errorf("locks taken in the opposite order: %v", err)
	}
	w.Must(tx.Rollback(ctx))
	w.Must(<-done)
}

// waitBlocked waits until somebody waits for the transaction of this backend.
func waitBlocked(w *famtest.World, pid int) {
	w.T.Helper()
	for range 500 {
		var waiting bool
		w.Must(w.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting))
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.T.Fatal("nothing waits")
}

func TestLockOrder(t *testing.T) {
	w := famtest.New(t, catalog)
	tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": tk.ID})
	// The task first, then the event that blocks its time.
	holdAndCheck(w, tk.ID, ev.ID, func() error {
		_, err := famtest.Try[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version,
			"start": "2027-01-03T10:00", "move_task": true})
		return err
	})
	// The series first, then its changed occurrence.
	s := create(w, "adam", args{"title": "Kroužek", "start": "2027-01-04T16:00", "repeat": args{"freq": "weekly"}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "start": "2027-01-12T17:00"})
	holdAndCheck(w, s.ID, one.ID, func() error {
		_, err := famtest.Try[calendar.Saved](w, "adam", "event_cancel", args{"id": one.ID})
		return err
	})
}

func TestSeriesChangeKeepsValidExceptions(t *testing.T) {
	w := famtest.New(t, catalog)
	s := create(w, "adam", args{"title": "Kroužek", "start": "2027-01-04T16:00", "space": "family", "repeat": args{"freq": "weekly"}})
	moved := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "start": "2027-01-12T17:00"})
	late := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": get(w, "adam", s.ID).Version, "scope": "this",
		"occurrence": "2027-02-01T16:00", "title": "Kroužek venku"})
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": s.ID, "scope": "this", "occurrence": "2027-01-04T16:00"})
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": s.ID, "scope": "this", "occurrence": "2027-01-18T16:00"})
	attach(w, "adam", late.ID)

	// Only the end of the series changes: what is inside stays.
	got := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": get(w, "adam", s.ID).Version, "scope": "all",
		"repeat": args{"freq": "weekly", "until": "2027-01-25"}})
	want := []string{"2027-01-12T17:00 Kroužek", "2027-01-25T16:00 Kroužek"}
	if l := starts(list(w, "adam", "2027-01-04", 40)); !slices.Equal(l, want) {
		t.Fatalf("kept: %v", l)
	}
	if len(got.Dropped) != 1 || got.Dropped[0].ID != late.ID || got.Dropped[0].Occurrence != "2027-02-01T16:00" {
		t.Fatalf("dropped: %+v", got.Dropped)
	}
	// The dropped occurrence is a cancelled event with its attachment.
	if e := get(w, "adam", late.ID); e.Status != calendar.Cancelled || e.SeriesID != "" || files(w, late.ID) != 1 {
		t.Errorf("kept record: %+v, files %d", e.Event, files(w, late.ID))
	}

	// Another time of day: no key stays, and all of it is said.
	attach(w, "adam", moved.ID)
	got = famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": get(w, "adam", s.ID).Version, "scope": "all",
		"start": "18:00"})
	var keys []string
	for _, d := range got.Dropped {
		keys = append(keys, d.Occurrence)
	}
	if !slices.Equal(keys, []string{"2027-01-04T16:00", "2027-01-11T16:00", "2027-01-18T16:00"}) || !strings.Contains(got.Text(), "neplatí") {
		t.Errorf("dropped: %v %q", keys, got.Text())
	}
	if files(w, moved.ID) != 1 {
		t.Error("attachment of the moved occurrence is gone")
	}
}

func TestCancellingAChangedOccurrenceKeepsItsFiles(t *testing.T) {
	w := famtest.New(t, catalog)
	s := create(w, "adam", args{"title": "Kroužek", "start": "2027-01-04T16:00", "repeat": args{"freq": "weekly"}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-01-11T16:00", "title": "Jinak"})
	attach(w, "adam", one.ID)
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": one.ID})
	if files(w, one.ID) != 1 {
		t.Error("attachment deleted")
	}
}

func attach(w *famtest.World, who, id string) {
	w.T.Helper()
	w.Must(w.Runner.Within(ctx, w.IDs[who], "event_update", "", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(ctx, c, calendar.KindEvent, id, 0)
		if err != nil {
			return err
		}
		_, err = core.AddFile(ctx, c, o, "scan", "note.txt", []byte("text"))
		return err
	}))
}

func files(w *famtest.World, id string) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM files WHERE object_id=$1`, id).Scan(&n))
	return n
}

func TestTheSecondReadingOfATime(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Noční směna", "start": "2027-10-31T02:15:00+01:00", "end": "2027-10-31T02:45:00+01:00"})
	check := func(what string, e calendar.Saved, start string, minutes int) {
		t.Helper()
		if e.StartAt == nil || e.StartAt.Format(time.RFC3339) != start || e.EndAt.Sub(*e.StartAt) != time.Duration(minutes)*time.Minute {
			t.Errorf("%s: %v %v", what, e.StartAt, e.EndAt)
		}
	}
	check("created", ev, "2027-10-31T01:15:00Z", 30)
	check("read", get(w, "adam", ev.ID), "2027-10-31T01:15:00Z", 30)
	// Another change keeps it; a local end read twice falls after the start.
	up := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": ev.Version, "end": "2027-10-31T02:30"})
	check("end changed", up, "2027-10-31T01:15:00Z", 15)
	// The first reading stays the rule for a local time.
	up = famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": ev.ID, "version": up.Version, "start": "2027-10-31T02:15"})
	check("local", up, "2027-10-31T00:15:00Z", 15)

	s := create(w, "adam", args{"title": "Hlídka", "start": "2027-10-24T02:15", "repeat": args{"freq": "weekly"}})
	one := famtest.Do[calendar.Saved](w, "adam", "event_update", args{"id": s.ID, "version": s.Version, "scope": "this",
		"occurrence": "2027-10-31T02:15", "start": "2027-10-31T02:15:00+01:00"})
	check("occurrence", get(w, "adam", one.ID), "2027-10-31T01:15:00Z", 60)
}

// The hourly job must not plan from a state that is just being changed.
func TestRefreshWaitsForTheChange(t *testing.T) {
	w := famtest.New(t, catalog)
	ev := create(w, "adam", args{"title": "Schůzka", "start": "2027-01-05T10:00", "remind_before": []int{60}})
	tick(w)
	w.SetClock("2026-12-30 21:00")

	held, release := make(chan int), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		err := w.Runner.Within(ctx, w.IDs["adam"], "event_update", "", ops.Change, func(c *ops.Call) error {
			if _, _, err := calendar.Update(ctx, c, calendar.UpdateIn{ID: ev.ID, Version: ev.Version, Start: "2027-01-06T10:00"}); err != nil {
				return err
			}
			var pid int
			if err := c.Tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			held <- pid
			<-release
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}()
	pid := <-held
	go func() {
		defer wg.Done()
		if err := (&notify.Worker{Runner: w.Runner}).Tick(ctx); err != nil {
			t.Error(err)
		}
	}()
	waitBlocked(w, pid)
	close(release)
	wg.Wait()

	rows, err := w.Pool.Query(ctx, `SELECT at FROM notices WHERE object_id=$1 AND state='planned'`, ev.ID)
	w.Must(err)
	at, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	w.Must(err)
	if len(at) != 1 || !at[0].Equal(famtest.Local(t, "2027-01-06 09:00")) {
		t.Errorf("planned: %v", at)
	}
}

// Only a reminder that reaches the person silences the one of the event.
func TestReminderWithoutTheModuleOfTasks(t *testing.T) {
	w := famtest.New(t, catalog)
	tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-02T10:00"})
	create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{0}})
	_, err := w.Pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES('modules','{"todo":false}') ON CONFLICT (key) DO UPDATE SET value=excluded.value`)
	w.Must(err)
	// The reminder of the task is still waiting when the one of the event goes out.
	_, err = w.Pool.Exec(ctx, `UPDATE notices SET not_before=at + interval '1 hour' WHERE object_id=$1`, tk.ID)
	w.Must(err)
	w.SetClock("2027-01-02 10:00")
	tick(w)
	if items := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items; len(items) != 1 {
		t.Errorf("reminders: %+v", items)
	}
}

// What the task has said stays said when its module is switched off before the
// reminder of the blocked time goes out.
func TestTaskReminderAlreadySaidCountsWithoutTheModule(t *testing.T) {
	w := famtest.New(t, catalog)
	tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{0}})
	_, err := w.Pool.Exec(ctx, `UPDATE notices SET not_before=at + interval '30 minutes' WHERE object_id=$1`, ev.ID)
	w.Must(err)
	w.SetClock("2027-01-02 10:00")
	w.Advance(12345 * time.Millisecond)
	tick(w)
	_, err = w.Pool.Exec(ctx, `INSERT INTO settings(key,value) VALUES('modules','{"todo":false}') ON CONFLICT (key) DO UPDATE SET value=excluded.value`)
	w.Must(err)
	w.Advance(31 * time.Minute)
	tick(w)
	var said int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM deliveries WHERE state='sent'`).Scan(&said))
	if said != 1 {
		t.Errorf("said %d times", said)
	}
}

// More events than can be read is an error, never a silently shorter calendar.
func TestTooManyEventsIsAnError(t *testing.T) {
	w := famtest.New(t, catalog)
	for _, title := range []string{"Zubař", "Kroužek"} {
		famtest.Do[any](w, "adam", "event_create", famtest.Args{"title": title, "start": "2027-01-05"})
	}
	calendar.SetMaxEvents(t, 2)
	famtest.Do[any](w, "adam", "event_list", famtest.Args{"from": "2027-01-01"})
	calendar.SetMaxEvents(t, 1)
	w.Refused("adam", "event_list", famtest.Args{"from": "2027-01-01"}, domain.ErrInvalid)
	// Others are not stopped by a full calendar; they are told.
	if d := famtest.Do[agenda.Day](w, "adam", "agenda_get", famtest.Args{"date": "2027-01-05"}); len(d.Events) != 1 || len(d.Missing) != 1 {
		t.Errorf("agenda: %+v", d)
	}
	for who, unknown := range map[string]bool{"adam": true, "bara": false} {
		s := famtest.Do[calendar.Saved](w, who, "event_create", famtest.Args{"title": "Trénink", "start": "2027-01-05"})
		if s.ID == "" || s.ConflictsUnknown != unknown {
			t.Errorf("%s: overlaps unknown %v", who, s.ConflictsUnknown)
		}
	}
}

// Ten overlaps are all of them, the eleventh is at least admitted.
func TestMoreOverlapsThanAreListed(t *testing.T) {
	w := famtest.New(t, catalog)
	for i := range 11 {
		s := create(w, "adam", args{"title": "Schůzka", "start": "2027-01-05T10:00"})
		if len(s.Conflicts) != i || s.ConflictsUnknown {
			t.Fatalf("%d: %d overlaps, unknown %v", i, len(s.Conflicts), s.ConflictsUnknown)
		}
	}
	if s := create(w, "adam", args{"title": "Schůzka", "start": "2027-01-05T10:00"}); len(s.Conflicts) != 10 || !s.ConflictsUnknown {
		t.Errorf("%d overlaps, unknown %v", len(s.Conflicts), s.ConflictsUnknown)
	}
}

// Every day of a year-long daily event reaches into the month.
func TestLongDailySeriesIsWhole(t *testing.T) {
	first, _ := recur.ParseDate("2026-01-01")
	s := calendar.Spec{Title: "x", AllDay: true, Date: first, Days: 366, TZ: "Europe/Prague", Rule: &recur.Rule{Freq: "daily"}}
	from, _ := recur.ParseDate("2028-01-01")
	got, err := s.Occurrences(calendar.Window{From: from, To: from.AddDays(42), Loc: famtest.Prague}, nil)
	if err != nil || len(got) != 366+42-1 {
		t.Errorf("%d occurrences, %v", len(got), err)
	}
}

// E1: a task of a whole day is taken over without start, with the same care.
func TestBlockedDayIsTakenFromTheTask(t *testing.T) {
	w := famtest.New(t, catalog)
	secret := task(w, "adam", args{"title": "Přání", "due": "2027-01-05"})
	w.Refused("adam", "event_create", args{"todo_id": secret.ID, "space": "family", "title": "Obsazeno"}, domain.ErrInvalid)
	if ev := create(w, "adam", args{"todo_id": secret.ID}); ev.Start != "2027-01-05" || !ev.AllDay {
		t.Errorf("%+v", ev)
	}
}

// C1: an occurrence marked on its own stays so whatever its series does, and
// one hidden only by its series shows again with it.
func TestOccurrenceKeepsItsOwnSensitivity(t *testing.T) {
	w := famtest.New(t, catalog)
	s := create(w, "adam", args{"title": "Terapie", "space": "family", "start": "2027-01-04T16:00", "repeat": args{"freq": "weekly"}})
	change := func(id string, a args) calendar.Saved {
		t.Helper()
		a["id"], a["version"] = id, get(w, "adam", id).Version
		return famtest.Do[calendar.Saved](w, "adam", "event_update", a)
	}
	secret := change(s.ID, args{"scope": "this", "occurrence": "2027-01-11T16:00", "title": "Lékař", "quiet": true})
	plain := change(s.ID, args{"scope": "this", "occurrence": "2027-01-18T16:00", "title": "Jinde"})
	change(s.ID, args{"scope": "all", "quiet": true})
	change(plain.ID, args{"place": "Doma"}) // a change inside the sensitive series marks nothing
	change(s.ID, args{"scope": "all", "quiet": false})
	if !get(w, "adam", secret.ID).Quiet {
		t.Error("the occurrence lost its own mark")
	}
	if get(w, "adam", plain.ID).Quiet {
		t.Error("the other occurrence stayed hidden")
	}
	// Its own mark is taken away on the occurrence itself.
	change(secret.ID, args{"quiet": false})
	if get(w, "adam", secret.ID).Quiet {
		t.Error("cannot be unmarked")
	}
}

// C2: what a blocked time took from its task is not shown by a device, or said
// for the family, where the task is not.
func TestBlockedTimeFollowsTheTaskOnDevices(t *testing.T) {
	w := famtest.New(t, catalog)
	w.Publish("panel", domain.ModCalendar)
	tk := task(w, "adam", args{"title": "Výsledky vyšetření", "space": "family", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": tk.ID, "prepare": true})
	own := create(w, "adam", args{"todo_id": task(w, "adam", args{"title": "Jiný", "space": "family"}).ID,
		"space": "family", "title": "Obsazeno", "start": "2027-01-02T12:00"})
	shown := func() []string { return starts(list(w, "panel", "2027-01-02", 1)) }
	if got := shown(); !slices.Equal(got, []string{"2027-01-02T12:00 Obsazeno"}) {
		t.Errorf("panel: %v", got)
	}
	w.Refused("panel", "event_get", args{"id": ev.ID}, domain.ErrNotFound)
	if got := list(w, "bara", "2027-01-02", 1); len(got) != 2 {
		t.Errorf("people: %v", starts(got))
	}
	if p := famtest.Do[todo.List](w, "adam", "todo_list", args{"about": ev.ID}).Items; len(p) != 1 || !p[0].Quiet {
		t.Errorf("preparation: %+v", p)
	}
	w.Publish("panel", domain.ModTodo)
	if got := shown(); len(got) != 2 {
		t.Errorf("the panel sees the task, so the time too: %v", got)
	}
	// Moved along with its task, the other one takes its term over too.
	famtest.Do[calendar.Saved](w, "adam", "event_cancel", args{"id": own.ID})
	hidden := task(w, "adam", args{"title": "Tajné", "due": "2027-01-03T10:00"})
	mine := create(w, "adam", args{"todo_id": hidden.ID, "space": "family", "title": "Obsazeno", "start": "2027-01-03T12:00"})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": hidden.ID, "version": hidden.Version, "due": "2027-01-04T10:00", "move_event": true})
	if got := list(w, "panel", "2027-01-04", 1); len(got) != 0 {
		t.Errorf("term of a private task on the panel: %v", starts(got))
	}
	if get(w, "bara", mine.ID).Start != "2027-01-04T10:00" {
		t.Error("not moved")
	}
}

// C6: the hourly job holds one series at a time.
func TestHourlyPlanningHoldsOneSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	a := create(w, "adam", args{"title": "A", "start": "2027-01-05T10:00", "remind_before": []int{60}})
	b := create(w, "adam", args{"title": "B", "start": "2027-01-06T10:00", "remind_before": []int{60}})
	first, second := a.ID, b.ID
	if second < first {
		first, second = second, first
	}
	holdAndCheck(w, second, first, func() error { return (&notify.Worker{Runner: w.Runner}).Tick(ctx) })
}

// A14: a reminder of the task that quiet hours put off says nothing now, so the
// exact one of the event goes out, whichever is looked at first.
func TestPutOffTaskReminderDoesNotSilenceTheEvent(t *testing.T) {
	for _, first := range []string{"task", "event"} {
		t.Run(first, func(t *testing.T) {
			w := famtest.New(t, catalog)
			tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-03T09:00", "remind_before": []int{660}})
			create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{660}})
			tick(w)
			w.SetClock("2027-01-02 22:00")
			if first == "task" {
				_, err := w.Pool.Exec(ctx, `UPDATE notices SET not_before=$2 WHERE object_id=$1`, tk.ID, famtest.Local(t, "2027-01-03 07:00"))
				w.Must(err)
				tick(w)
			} else {
				held, err := w.Pool.Begin(ctx)
				w.Must(err)
				defer func() { _ = held.Rollback(ctx) }()
				_, err = held.Exec(ctx, `SELECT 1 FROM notices WHERE object_id=$1 FOR UPDATE`, tk.ID)
				w.Must(err)
				tick(w)
			}
			if items := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil).Items; len(items) != 1 {
				t.Errorf("reminders at 22:00: %+v", items)
			}
		})
	}
}

// A hint that names an event without its ID is repeated only to who may still read it.
func TestReplayOfAHintAboutBlockedTime(t *testing.T) {
	w := famtest.New(t, catalog)
	task := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Daně", "due": "2027-01-02T10:00"})
	create(w, "adam", args{"title": "Blok na daně", "start": "2027-01-02T09:00", "todo_id": task.ID})
	w.IDs["adam"].Principal.AllowedTools = []string{"todo_update", "todo_get", "event_get"}
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["adam"].Principal.ID, w.IDs["adam"].Principal.AllowedTools)
	w.Must(err)
	in := args{"id": task.ID, "version": task.Version, "due": "2027-01-04T10:00", "request_id": "u-1"}
	if got := famtest.Do[todo.Saved](w, "adam", "todo_update", in); !strings.Contains(got.Hint, "Blok na daně") {
		t.Fatalf("hint: %q", got.Hint)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_update", in)
	_, err = w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["adam"].Principal.ID, []string{"todo_update", "todo_get"})
	w.Must(err)
	w.Refused("adam", "todo_update", in, domain.ErrNotFound)
}
