package todo_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops())
)

type args = famtest.Args

// phones is Home Assistant with one phone.
type phones struct {
	mu       sync.Mutex
	down     bool
	instance string
	sent     []ops.PushMessage
}

func (p *phones) PushServices(context.Context) (ops.Phones, error) {
	return ops.Phones{Instance: p.instance, Services: []string{"mobile_app_adam"}}, nil
}
func (p *phones) Push(_ context.Context, m ops.PushMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return errors.New("down")
	}
	if m.Instance != p.instance {
		return ops.ErrOtherHome
	}
	p.sent = append(p.sent, m)
	return nil
}
func (p *phones) take() []ops.PushMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.sent
	p.sent = nil
	return out
}

func tick(w *famtest.World) {
	w.T.Helper()
	// A new worker each time: nothing may live only in its memory.
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func pair(w *famtest.World, who string, p *phones) {
	w.T.Helper()
	w.Runner.Env.Push = p
	d := famtest.Do[notify.Device](w, who, "notify_device_add", args{"service": "mobile_app_adam"})
	sent := p.take()
	if len(sent) != 1 {
		w.T.Fatalf("code: %v", sent)
	}
	code := sent[0].Body[strings.LastIndex(sent[0].Body, " ")+1:]
	if v := famtest.Do[notify.Verified](w, who, "notify_device_verify", args{"id": d.ID, "code": code}); !v.Verified {
		w.T.Fatalf("verify: %+v", v)
	}
}

func inbox(w *famtest.World, who string) []notify.InboxItem {
	w.T.Helper()
	return famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items
}

// The first acceptance scenario of the specification.
func TestShoppingAtTen(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	in := args{"title": "Převzít nákup z Rohlíku", "due": "22:00", "request_id": "r-1"}
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", in)
	again := famtest.Do[todo.Saved](w, "adam", "todo_create", in)
	if s.ID != again.ID {
		t.Error("a repeated request made another task")
	}
	want := time.Date(2026, 12, 30, 21, 0, 0, 0, time.UTC)
	if s.DueAt == nil || !s.DueAt.Equal(want) || s.Due != "dnes 22:00" || s.Visibility != "jen vy" ||
		s.Reminder.State != "planned" || s.Reminder.Count != 1 || !s.Reminder.At.Equal(want) || !slices.Equal(s.Reminder.Channels, []string{"hub", "mobile"}) {
		t.Fatalf("created: %+v %+v", s.Todo, s.Reminder)
	}
	var agents int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM tasks`).Scan(&agents))
	if agents != 0 {
		t.Error("the agents' queue has it too")
	}
	w.SetClock("2026-12-30 21:59")
	tick(w)
	if n := len(p.take()); n != 0 {
		t.Fatalf("%d messages before the time", n)
	}
	w.SetClock("2026-12-30 22:00")
	tick(w)
	tick(w)
	sent := p.take()
	if len(sent) != 1 || strings.Contains(sent[0].Title+sent[0].Body, "Rohlík") || len(sent[0].Actions) != 0 {
		t.Fatalf("at ten: %+v", sent)
	}
	if in := inbox(w, "adam"); len(in) != 1 || in[0].Title != "Převzít nákup z Rohlíku" || in[0].State != "sent" {
		t.Fatalf("inbox: %+v", in)
	}
	// What is private is decided after a login in the Hub.
	famtest.Do[any](w, "adam", "notice_confirm", args{"id": inbox(w, "adam")[0].ID, "action": "snooze15"})
	got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID})
	if !got.DueAt.Equal(want) || got.Reminder.At == nil || !got.Reminder.At.Equal(want.Add(15*time.Minute)) {
		t.Fatalf("snoozed: %+v", got.Reminder)
	}
	w.SetClock("2026-12-30 22:05")
	if d := famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": s.ID}); d.Status != todo.Done || d.Reminder.Count != 0 {
		t.Fatalf("done: %+v", d)
	}
	w.SetClock("2026-12-30 22:16")
	tick(w)
	if sent := p.take(); len(sent) != 0 {
		t.Fatalf("told after it was done: %+v", sent)
	}
	if in := inbox(w, "adam"); len(in) != 0 {
		t.Fatalf("inbox after it was done: %+v", in)
	}
}

func TestDue(t *testing.T) {
	w := famtest.New(t, catalog)
	w.Refused("adam", "todo_create", args{"title": "Pozdě", "due": "18:00"}, domain.ErrInvalid)
	w.Refused("adam", "todo_create", args{"title": "Nesmysl", "due": "zítra"}, domain.ErrInvalid)
	day := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Celý den", "due": "2026-12-31"})
	if day.DueAt != nil || day.Due != "zítra" || day.Reminder.Count != 0 {
		t.Errorf("whole day: %+v", day)
	}
	w.Refused("adam", "todo_create", args{"title": "x", "due": "2026-12-31", "remind_before": []int{10}}, domain.ErrInvalid)
	more := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Předstihy", "due": "2026-12-31T10:00", "remind_before": []int{60, 0, 60}})
	if more.Reminder.Count != 2 {
		t.Errorf("reminders: %+v", more.Reminder)
	}
	moved := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": more.ID, "version": more.Version, "due": "2027-01-02T10:00"})
	if moved.Reminder.Count != 2 || !moved.Reminder.At.Equal(famtest.Local(t, "2027-01-02 09:00")) {
		t.Errorf("moved: %+v", moved.Reminder)
	}
	w.Refused("adam", "todo_update", args{"id": more.ID, "version": more.Version, "title": "staré"}, domain.ErrVersionConflict)
}

func TestOutages(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	mk := func(due string) string {
		return famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Úkol " + due, "due": due}).ID
	}
	mk("19:10")
	mk("21:00")
	w.SetClock("2026-12-30 21:30") // the Hub was off: 19:10 is over the limit, 21:00 is not
	tick(w)
	if n := len(p.take()); n != 1 {
		t.Fatalf("%d messages after an outage", n)
	}
	states := map[string]string{}
	for _, i := range inbox(w, "adam") {
		states[i.Title] = i.State
	}
	if states["Úkol 19:10"] != "missed" || states["Úkol 21:00"] != "sent" {
		t.Fatalf("states: %v", states)
	}
	// Home Assistant is down for a while.
	mk("21:40")
	p.down = true
	w.SetClock("2026-12-30 21:40")
	tick(w)
	p.down = false
	tick(w)
	if n := len(p.take()); n != 0 {
		t.Fatal("no pause between tries")
	}
	w.Advance(time.Minute)
	tick(w)
	tick(w)
	if n := len(p.take()); n != 1 {
		t.Fatalf("%d messages after a repeated try", n)
	}
}

func TestWorkersDoNotDouble(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	for range 8 {
		famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Souběh", "due": "19:30"})
	}
	w.SetClock("2026-12-30 19:30")
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if err := (&notify.Worker{Runner: w.Runner}).Tick(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	tick(w)
	if n := len(p.take()); n != 8 {
		t.Fatalf("%d messages for 8 tasks", n)
	}
}

func TestSharedTask(t *testing.T) {
	w := famtest.New(t, catalog)
	w.Refused("cizi", "todo_create", args{"title": "x", "space": "family"}, domain.ErrNotFound)
	w.Refused("dite", "todo_create", args{"title": "x", "space": "family"}, domain.ErrForbidden)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Uklidit", "space": "family", "assignees": []string{"bara", "dite"}, "due": "20:00"})
	w.Refused("cizi", "todo_get", args{"id": s.ID}, domain.ErrNotFound)
	w.Refused("panel", "todo_get", args{"id": s.ID}, domain.ErrNotFound)
	if s.Reminder.Count != 2 || s.Reminder.At != nil {
		t.Errorf("reminders of others: %+v", s.Reminder)
	}
	// Both finish at once: one completion.
	var wg sync.WaitGroup
	for _, who := range []string{"bara", "adam", "dite"} {
		wg.Go(func() {
			if _, err := famtest.Try[todo.Saved](w, who, "todo_complete", args{"id": s.ID}); err != nil {
				t.Errorf("%s: %v", who, err)
			}
		})
	}
	wg.Wait()
	var n int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM object_events WHERE object_id=$1 AND action='done'`, s.ID).Scan(&n))
	if n != 1 {
		t.Errorf("%d completions", n)
	}
	// Everyone alone.
	e := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zuby", "space": "family", "assignees": []string{"bara", "dite"}, "everyone": true, "due": "20:00"})
	if d := famtest.Do[todo.Saved](w, "dite", "todo_complete", args{"id": e.ID}); d.Status != todo.Open || d.Reminder.Count != 1 {
		t.Errorf("one part: %s %+v", d.Status, d.Reminder)
	}
	w.Refused("dite", "todo_complete", args{"id": e.ID, "person": "bara"}, domain.ErrForbidden)
	if d := famtest.Do[todo.Saved](w, "bara", "todo_complete", args{"id": e.ID}); d.Status != todo.Done {
		t.Errorf("both parts: %s", d.Status)
	}
	// A child does not touch the task of somebody else, nor edits its own.
	o := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Pro Báru", "space": "family", "assignees": []string{"bara"}})
	w.Refused("dite", "todo_complete", args{"id": o.ID}, domain.ErrForbidden)
	w.Refused("dite", "todo_update", args{"id": o.ID, "version": o.Version, "title": "x"}, domain.ErrForbidden)
}

func TestRightTakenAway(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Tajné", "space": "rodice", "assignees": []string{"bara"}, "due": "20:00"})
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`, w.IDs["bara"].Principal.ID, w.Spaces["rodice"])
	w.Must(err)
	w.SetClock("2026-12-30 20:00")
	tick(w)
	var state string
	w.Must(w.Pool.QueryRow(ctx, `SELECT state FROM notices`).Scan(&state))
	if state != "cancelled" {
		t.Errorf("notice is %s", state)
	}
}

func TestPanelSeesOnlyWhatIsPublished(t *testing.T) {
	w := famtest.New(t, catalog)
	mk := func(space string, quiet bool) string {
		return famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "V " + space, "space": space, "due": "20:00", "quiet": quiet}).ID
	}
	pub := mk("family", false)
	mk("family", true)
	mk("rodice", false)
	mk("private:adam", false)
	if l := famtest.Do[todo.List](w, "panel", "todo_list", nil); len(l.Items) != 0 {
		t.Fatalf("before publishing: %+v", l)
	}
	w.Refused("panel", "todo_create", args{"title": "x"}, domain.ErrForbidden)
	w.Publish("panel", domain.ModTodo)
	if l := famtest.Do[todo.List](w, "panel", "todo_list", nil); len(l.Items) != 1 || l.Items[0].ID != pub {
		t.Fatalf("published: %+v", l)
	}
	d := famtest.Do[agenda.Day](w, "panel", "agenda_get", nil)
	if n := len(d.Mine) + len(d.Unassigned) + len(d.Others) + len(d.Overdue); n != 1 {
		t.Fatalf("agenda of the panel has %d: %+v", n, d)
	}
	if s := famtest.Do[todo.Saved](w, "panel", "todo_create", args{"title": "Z panelu", "space": "family"}); s.Space != "family" || s.Author != "Panel" {
		t.Errorf("from the panel: %+v", s.Object)
	}
}

func TestAgenda(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Včerejší", "due": "19:05"})
	w.SetClock("2026-12-31 08:00")
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Moje", "due": "2026-12-31"})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Nikoho", "space": "family", "due": "2026-12-31"})
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Bářino", "space": "family", "assignees": []string{"bara"}, "due": "2026-12-31"})
	d := famtest.Do[agenda.Day](w, "adam", "agenda_get", nil)
	if len(d.Mine) != 1 || d.Mine[0].Title != "Moje" || len(d.Unassigned) != 1 || len(d.Overdue) != 1 || len(d.Others) != 0 {
		t.Fatalf("agenda: %+v", d)
	}
	// Just after midnight at home it is still yesterday in UTC.
	w.SetClock("2027-01-01 00:30")
	if d := famtest.Do[agenda.Day](w, "adam", "agenda_get", nil); d.From.String() != "2027-01-01" || len(d.Overdue) != 3 {
		t.Fatalf("after midnight: %+v", d)
	}
}

func TestChildReopensOnlyItsPart(t *testing.T) {
	w := famtest.New(t, catalog)
	e := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zuby", "space": "family", "assignees": []string{"bara", "dite"}, "everyone": true})
	for _, who := range []string{"bara", "dite"} {
		famtest.Do[todo.Saved](w, who, "todo_complete", args{"id": e.ID})
	}
	r := famtest.Do[todo.Saved](w, "dite", "todo_reopen", args{"id": e.ID})
	if r.Status != todo.Open || r.People[0].DoneAt == nil || r.People[1].DoneAt != nil {
		t.Errorf("reopened: %+v", r.People)
	}
	o := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Zrušený", "space": "family", "assignees": []string{"dite"}})
	famtest.Do[todo.Saved](w, "adam", "todo_cancel", args{"id": o.ID})
	w.Refused("dite", "todo_reopen", args{"id": o.ID}, domain.ErrForbidden)
}

func TestReminderRespectsTheRightToTheTool(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Pro Báru", "space": "family", "assignees": []string{"bara"}, "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	in := inbox(w, "bara")
	if len(in) != 1 {
		t.Fatalf("inbox: %+v", in)
	}
	w.IDs["bara"].Principal.AllowedTools = []string{"notice_list", "notice_confirm", "todo_get"}
	w.Refused("bara", "notice_confirm", args{"id": in[0].ID, "action": "done"}, domain.ErrForbidden)
	w.IDs["bara"].Principal.AllowedTools = []string{"notice_list", "notice_confirm"}
	if in := inbox(w, "bara"); len(in) != 0 {
		t.Errorf("shown without the right to read tasks: %+v", in)
	}
}

func TestChildDoesNotOverruleAParent(t *testing.T) {
	w := famtest.New(t, catalog)
	mk := func(more args) string {
		in := args{"title": "Koš", "space": "family", "assignees": []string{"dite"}, "due": "2027-01-04"}
		for k, v := range more {
			in[k] = v
		}
		return famtest.Do[todo.Saved](w, "adam", "todo_create", in).ID
	}
	weekly := args{"repeat": args{"freq": "weekly"}}
	left := mk(weekly)
	famtest.Do[todo.Saved](w, "adam", "todo_cancel", args{"id": left}) // one occurrence: skipped
	w.Refused("dite", "todo_reopen", args{"id": left}, domain.ErrForbidden)
	own := mk(weekly)
	famtest.Do[todo.Saved](w, "dite", "todo_skip", args{"id": own})
	famtest.Do[todo.Saved](w, "dite", "todo_reopen", args{"id": own})
	all := mk(args{"assignees": []string{"bara", "dite"}, "everyone": true})
	w.Refused("dite", "todo_skip", args{"id": all}, domain.ErrForbidden)
	famtest.Do[todo.Saved](w, "adam", "todo_skip", args{"id": all})
}
