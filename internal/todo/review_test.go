package todo_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

// The button of a family task comes back through the panel account of Home
// Assistant. It serves once and only the task as it was announced.
func TestPhoneButtons(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	announce := func(at string) (todo.Saved, []ops.PushAction) {
		s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš " + at, "space": "family", "due": at})
		w.SetClock("2026-12-30 " + at)
		tick(w)
		sent := p.take()
		if len(sent) != 1 || sent[0].Title != "Koš "+at || len(sent[0].Actions) != 2 {
			t.Fatalf("%s: %+v", at, sent)
		}
		return s, sent[0].Actions
	}
	s, act := announce("20:00")
	famtest.Do[any](w, "panel", "notice_act", args{"action": act[1].ID})
	w.Refused("panel", "notice_act", args{"action": act[1].ID}, domain.ErrNotFound)
	if r := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}).Reminder; r.At == nil || !r.At.Equal(famtest.Local(t, "2026-12-30 20:15")) {
		t.Fatalf("snoozed: %+v", r)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
	s, act = announce("20:30")
	famtest.Do[any](w, "panel", "notice_act", args{"action": act[0].ID})
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); got.Status != todo.Done {
		t.Fatalf("done by the button: %+v", got)
	}
	s, act = announce("21:00")
	famtest.Do[todo.Saved](w, "bara", "todo_update", args{"id": s.ID, "version": s.Version, "title": "Něco jiného"})
	w.Refused("panel", "notice_act", args{"action": act[0].ID}, domain.ErrNotFound)
}

// The same phone name in another Home Assistant may be somebody else's.
func TestPhoneOfAnotherHome(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{instance: "first"}
	pair(w, "adam", p)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00"})
	p.instance = "second"
	w.SetClock("2026-12-30 20:00")
	tick(w)
	p.instance = "first"
	w.SetClock("2026-12-30 20:30")
	tick(w)
	if n := len(p.take()); n != 0 {
		t.Fatalf("%d messages without a new confirmation", n)
	}
	if in := inbox(w, "adam"); len(in) != 1 {
		t.Fatalf("inbox: %+v", in)
	}
}

func TestWaitingMessageFollowsTheTask(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	s := famtest.Do[todo.Saved](w, "bara", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00", "assignees": []string{"adam"}})
	p.down = true
	w.SetClock("2026-12-30 20:00")
	tick(w)
	p.down = false
	famtest.Do[todo.Saved](w, "bara", "todo_update", args{"id": s.ID, "version": s.Version, "assignees": []string{"bara"}})
	w.SetClock("2026-12-30 20:10")
	tick(w)
	if sent := p.take(); len(sent) != 0 {
		t.Fatalf("told to who no longer has it: %+v", sent)
	}
}

func TestSnoozeSurvivesARename(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "20:00"})
	famtest.Do[todo.Saved](w, "adam", "todo_snooze", args{"id": s.ID, "until": "20:15"})
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "title": "Popelnice"})
	if got.Reminder.Count != 1 || !got.Reminder.At.Equal(famtest.Local(t, "2026-12-30 20:15")) {
		t.Fatalf("%+v", got.Reminder)
	}
}

// Quiet hours move a reminder ahead of the term, but never past the term.
func TestQuietHoursAndLead(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Vlak", "due": "2026-12-31T07:30", "remind_before": []int{120}})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Letadlo", "due": "2026-12-31T06:30", "remind_before": []int{60}})
	for _, step := range []struct {
		at   string
		want int
	}{{"05:30", 1}, {"06:59", 1}, {"07:00", 2}} {
		w.SetClock("2026-12-31 " + step.at)
		tick(w)
		if n := len(inbox(w, "adam")); n != step.want {
			t.Fatalf("%s: %d reminders, want %d", step.at, n, step.want)
		}
	}
}

func TestInboxHidesWhatIsNoLongerReadable(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Dárek", "space": "rodice", "due": "20:00", "assignees": []string{"bara"}})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	id := inbox(w, "bara")[0].ID
	_, err := w.Pool.Exec(ctx, `UPDATE memberships m SET revoked_at=now() FROM spaces s WHERE s.id=m.space_id AND s.slug='rodice' AND m.principal_id=$1`, w.IDs["bara"].Principal.ID)
	w.Must(err)
	w.Refused("bara", "notice_confirm", args{"id": id}, domain.ErrNotFound)
	if n := famtest.Do[map[string]int](w, "bara", "notice_confirm", nil)["confirmed"]; n != 0 {
		t.Errorf("confirmed tells about %d hidden", n)
	}
}

// An answer kept for a repeated request is given only to who may still read it.
func TestReplayAfterUnpublishing(t *testing.T) {
	w := famtest.New(t, catalog)
	w.Publish("panel", domain.ModTodo)
	in := args{"title": "Z panelu", "space": "family", "request_id": "p-1"}
	w.Refused("panel", "todo_create", args{"title": "Mně"}, domain.ErrForbidden)
	w.Refused("panel", "todo_create", args{"title": "Rodičům", "space": "rodice"}, domain.ErrForbidden)
	famtest.Do[todo.Saved](w, "panel", "todo_create", in)
	famtest.Do[todo.Saved](w, "panel", "todo_create", in)
	_, err := w.Pool.Exec(ctx, `DELETE FROM publications`)
	w.Must(err)
	w.Refused("panel", "todo_create", in, domain.ErrNotFound)
}

func TestSameRequestWithAnotherOrderInside(t *testing.T) {
	w := famtest.New(t, catalog)
	var ids []string
	for _, repeat := range []string{`{"freq":"weekly","interval":2}`, `{"interval":2,"freq":"weekly"}`} {
		res, err := w.Runner.Do(ctx, w.IDs["adam"], "todo_create", fmt.Appendf(nil, `{"title":"Koš","due":"2027-01-04","request_id":"x","repeat":%s}`, repeat))
		w.Must(err)
		_, rest, _ := strings.Cut(strings.ReplaceAll(res.Text, `": "`, `":"`), `"id":"`)
		ids = append(ids, rest[:36])
	}
	if ids[0] != ids[1] {
		t.Error("two series from one request")
	}
}

func TestAboutDoesNotTellOfAHiddenRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	secret := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Tajné", "space": "rodice"})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Veřejné", "space": "family", "about": secret.ID})
	for who, want := range map[string]int{"adam": 1, "dite": 0} {
		if n := len(famtest.Do[todo.List](w, who, "todo_list", args{"about": secret.ID}).Items); n != want {
			t.Errorf("%s: %d", who, n)
		}
	}
}

// An edit of the series keeps the ID, files and postponing of its occurrences,
// and one that leaves the plan stays in the history when something was in it.
func TestSeriesEditKeepsOccurrences(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2027-01-04", "repeat": args{"freq": "weekly"}})
	w.Must(w.Runner.Within(ctx, w.IDs["adam"], "record_files", "file.add", ops.Change, func(c *ops.Call) error {
		o, err := core.LockWritable(ctx, c, "", s.ID, 0)
		if err == nil {
			_, err = core.AddFile(ctx, c, o, "", "a.txt", []byte("x"))
		}
		return err
	}))
	s = famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID})
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "title": "Popelnice"})
	if got.ID != s.ID || got.Title != "Popelnice" {
		t.Fatalf("renamed: %+v", got)
	}
	moved := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": got.Version, "scope": "all", "due": "2027-01-06"})
	if moved.DueDate.String() != "2027-01-06" {
		t.Fatalf("moved: %+v", moved)
	}
	if old := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); old.Status != todo.Cancelled {
		t.Fatalf("the one with a file: %+v", old)
	}
}

// Reopening an occurrence while its follow-up is being done ends one way or the
// other, never by a deadlock.
func TestReopenAgainstTheNextCompletion(t *testing.T) {
	w := famtest.New(t, catalog)
	for i := range 8 {
		a := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": fmt.Sprint("Filtr ", i), "space": "family", "due": "2026-12-30", "repeat": args{"freq": "after_done", "after_days": 30}})
		famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": a.ID})
		next := famtest.Do[todo.List](w, "adam", "todo_list", args{"query": a.Title}).Items[0]
		var wg sync.WaitGroup
		for who, call := range map[string][2]string{"adam": {"todo_reopen", a.ID}, "bara": {"todo_complete", next.ID}} {
			wg.Go(func() {
				_, err := w.Runner.Do(ctx, w.IDs[who], call[0], fmt.Appendf(nil, `{"id":%q}`, call[1]))
				if err != nil && domain.AsError(err).Code == domain.ErrInternal.Code {
					t.Errorf("%s: %v", call[0], err)
				}
			})
		}
		wg.Wait()
		if n := len(famtest.Do[todo.List](w, "adam", "todo_list", args{"query": a.Title}).Items); n != 1 {
			t.Errorf("%d open occurrences", n)
		}
	}
}

func TestLongLeadIsPlanned(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Denně", "due": "2026-12-31T10:00", "remind_before": []int{60 * 24 * 60}, "repeat": args{"freq": "daily"}})
	from := w.Runner.Env.Now()
	for d := range 45 {
		now := from.AddDate(0, 0, d)
		w.Runner.Env.Clock = func() time.Time { return now }
		tick(w)
	}
	var made, missing int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM todos WHERE due_at > $1 AND due_at < $2`, from.AddDate(0, 0, 61), from.AddDate(0, 0, 100)).Scan(&made))
	if made < 38 {
		t.Fatalf("only %d occurrences to look at", made)
	}
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM todos t WHERE due_at > $1 AND due_at < $2 AND NOT EXISTS (SELECT 1 FROM notices n WHERE n.object_id=t.object_id)`,
		from.AddDate(0, 0, 61), from.AddDate(0, 0, 100)).Scan(&missing))
	if missing != 0 {
		t.Errorf("%d occurrences without the reminder", missing)
	}
}

func TestDayOfTheHousehold(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Hovor", "due": "2027-01-01T22:00", "time_zone": "America/New_York"})
	w.SetClock("2027-01-02 01:00")
	if n := len(famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "today"}).Items); n != 1 {
		t.Errorf("today: %d", n)
	}
}

// Adam confirms in the Hub while the button waits: it must not act any more.
func TestButtonAfterConfirming(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	button := p.take()[0].Actions[0].ID
	// Somebody holds the task; the button has already found its notice.
	hold, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer func() { _ = hold.Rollback(ctx) }()
	_, err = hold.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE`, s.ID)
	w.Must(err)
	done := make(chan error, 1)
	go func() {
		_, err := w.Runner.Do(ctx, w.IDs["panel"], "notice_act", fmt.Appendf(nil, `{"action":%q}`, button))
		done <- err
	}()
	waiting := 0
	for began := time.Now(); waiting == 0 && time.Since(began) < 5*time.Second; time.Sleep(10 * time.Millisecond) {
		w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&waiting))
	}
	famtest.Do[any](w, "adam", "notice_confirm", args{"id": inbox(w, "adam")[0].ID})
	w.Must(hold.Rollback(ctx))
	if err := <-done; domain.AsError(err).Code != domain.ErrNotFound.Code {
		t.Errorf("the used button answered %v", err)
	}
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); got.Status != todo.Open {
		t.Errorf("done by a button that no longer held: %+v", got.Todo)
	}
}

func TestSnoozeStopsTheWaitingMessage(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00"})
	p.down = true
	w.SetClock("2026-12-30 20:00")
	tick(w)
	p.down = false
	famtest.Do[todo.Saved](w, "adam", "todo_snooze", args{"id": s.ID, "until": "20:30"})
	w.SetClock("2026-12-30 20:10")
	tick(w)
	if n := len(p.take()); n != 0 {
		t.Fatalf("%d messages before the postponed time", n)
	}
	w.SetClock("2026-12-30 20:30")
	tick(w)
	if n := len(p.take()); n != 1 {
		t.Fatalf("%d messages at the postponed time", n)
	}
}

// Notices of a module that is off take no places in the inbox.
func TestInboxPlaces(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	_, err := w.Pool.Exec(ctx, `WITH o AS (INSERT INTO objects(space_id,author_id,kind,module,title,created_at,updated_at)
			SELECT o.space_id,o.author_id,'other','lists','Jiné',o.created_at,o.updated_at FROM objects o, generate_series(1,120) WHERE o.kind='todo' RETURNING id)
		INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,created_at) SELECT id,$1,'todo','','x',$2,true,'sent',$2 FROM o`,
		w.IDs["adam"].Principal.ID, w.Clock().Add(time.Second))
	w.Must(err)
	if n := len(inbox(w, "adam")); n != 1 {
		t.Fatalf("%d in the inbox", n)
	}
	if n := famtest.Do[map[string]int](w, "adam", "notice_confirm", nil)["confirmed"]; n != 1 {
		t.Errorf("confirmed %d", n)
	}
}

func TestSameNumberWrittenOtherwise(t *testing.T) {
	w := famtest.New(t, catalog)
	for _, priority := range []string{"1.0", "1"} {
		if _, err := w.Runner.Do(ctx, w.IDs["adam"], "todo_create", []byte(`{"title":"Koš","request_id":"x","due":"2027-01-04T10:00","remind_before":[`+priority+`]}`)); err != nil {
			t.Errorf("%s: %v", priority, err)
		}
	}
}

// A fixed series with several prepared occurrences turned into an interval
// leaves one of them, also when edited from one that is done.
func TestFixedSeriesIntoInterval(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "due": "2026-12-30", "repeat": args{"freq": "weekly"}})
	s = famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "repeat": args{"freq": "after_done", "after_days": 30}})
	open := famtest.Do[todo.List](w, "adam", "todo_list", args{"query": "Filtr"}).Items
	if len(open) != 1 || open[0].DueDate.String() != "2027-01-06" {
		t.Fatalf("open: %+v", open)
	}
}

func TestMovedIntervalKeepsDayAndTimeTogether(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "due": "2027-01-04T10:00", "repeat": args{"freq": "after_done", "after_days": 30}})
	got := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "due": "2027-01-06T10:00"})
	if want := famtest.Local(t, "2027-01-06 10:00"); !got.DueAt.Equal(want) || got.DueDate.String() != "2027-01-06" || !got.Reminder.At.Equal(want) {
		t.Fatalf("%+v %+v", got.Todo, got.Reminder)
	}
}

// An occurrence somebody was already told about stays in the history.
func TestToldOccurrenceIsKept(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2026-12-31T10:00", "remind_before": []int{840}, "repeat": args{"freq": "weekly"}})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "due": "2027-01-02T10:00"})
	if old := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); old.Status != todo.Cancelled {
		t.Fatalf("%+v", old.Todo)
	}
}

func TestSkipCountsInTheZoneOfTheSeries(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Call", "due": "2026-12-31T10:00", "time_zone": "America/New_York", "repeat": args{"freq": "after_done", "after_days": 1}})
	w.SetClock("2027-01-01 01:00") // still 31 December in New York
	famtest.Do[todo.Saved](w, "adam", "todo_skip", args{"id": s.ID})
	next := famtest.Do[todo.List](w, "adam", "todo_list", args{"query": "Call"}).Items
	if len(next) != 1 || !next[0].DueAt.Equal(famtest.Local(t, "2027-01-01 16:00")) {
		t.Fatalf("%+v", next)
	}
}

// A search uses the rights of its own moment, not those of the login.
func TestSearchAfterLosingTheSpace(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Tajenka", "space": "rodice"})
	hits := func() int {
		list, err := (core.Search{Runner: w.Runner}).Matches(ctx, w.IDs["bara"], domain.SearchQuery{Text: "tajenka", Limit: 10})
		w.Must(err)
		return len(list)
	}
	if hits() != 1 {
		t.Fatal("not found before")
	}
	_, err := w.Pool.Exec(ctx, `UPDATE memberships m SET revoked_at=now() FROM spaces s WHERE s.id=m.space_id AND s.slug='rodice' AND m.principal_id=$1`, w.IDs["bara"].Principal.ID)
	w.Must(err)
	if hits() != 0 {
		t.Error("found after the space was taken away")
	}
}

// Occurrences are prepared some way ahead only, so the regular job has to
// carry on. The Hub runs once a day here.
func TestSeriesGoesOnByItself(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2027-01-04", "repeat": args{"freq": "weekly"}})
	from := w.Runner.Env.Now()
	for d := range 120 {
		w.Runner.Env.Clock = func() time.Time { return from.AddDate(0, 0, d) }
		tick(w)
	}
	var last time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT max(due_date) FROM todos`).Scan(&last))
	if last.Before(from.AddDate(0, 0, 119+31)) {
		t.Errorf("the last prepared day is %s", last.Format(time.DateOnly))
	}
}
