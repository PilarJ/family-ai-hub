package calendar_test

// Findings of the fifth review of M6–M15: F1, F2, F4 and G8.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/calendar"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/recur"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5/pgxpool"
)

type phone struct{ sent []ops.PushMessage }

func (*phone) PushServices(context.Context) (ops.Phones, error) { return ops.Phones{}, nil }
func (p *phone) Push(_ context.Context, m ops.PushMessage) error {
	p.sent = append(p.sent, m)
	return nil
}

// connect gives Adam a confirmed phone.
func connect(w *famtest.World) *phone {
	w.T.Helper()
	p := &phone{}
	w.Runner.Env.Push = p
	_, err := w.Pool.Exec(ctx, `INSERT INTO notify_devices(principal_id,service,name,created_at,verified_at,instance)
		VALUES($1,'mobile_app_x','x',$2,$2,'')`, w.IDs["adam"].Principal.ID, w.Clock())
	w.Must(err)
	return p
}

// F1: the term an event takes over from a private task by move_event is as
// hidden as one taken over at creation: in the preparation and on the phone.
func TestMovedTermOfAPrivateTaskStaysHidden(t *testing.T) {
	w := famtest.New(t, catalog)
	p := connect(w)
	secret := task(w, "adam", args{"title": "Tajné", "due": "2027-01-02T10:00"})
	ev := create(w, "adam", args{"todo_id": secret.ID, "space": "family", "title": "Obsazeno", "start": "2027-01-02T12:00",
		"prepare": true, "remind_before": []int{120}})
	prep := func() []todo.Todo {
		return famtest.Do[todo.List](w, "adam", "todo_list", args{"about": ev.ID}).Items
	}
	if got := prep(); len(got) != 1 || got[0].Quiet {
		t.Fatalf("before: %+v", got)
	}
	// The same day: the preparation that is there stays.
	up := famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": secret.ID, "version": secret.Version, "due": "2027-01-02T15:00", "move_event": true})
	if got := prep(); len(got) != 1 || !got[0].Quiet {
		t.Errorf("existing preparation: %+v", got)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": secret.ID, "version": up.Version, "due": "2027-01-04T15:00", "move_event": true})
	if got := prep(); len(got) != 1 || !got[0].Quiet {
		t.Errorf("new preparation: %+v", got)
	}
	w.SetClock("2027-01-04 13:00")
	tick(w)
	sent := 0
	for _, m := range p.sent {
		if strings.Contains(m.Title+m.Body, "Obsazeno") || strings.Contains(m.Body, "15:00") || strings.Contains(m.URL, ev.ID) {
			t.Errorf("the phone was told: %+v", m)
		}
		sent++
	}
	if sent == 0 {
		t.Error("nothing sent")
	}
}

// A term taken over from a task of the whole family is no secret.
func TestEventOfAFamilyTaskTellsThePhone(t *testing.T) {
	w := famtest.New(t, catalog)
	p := connect(w)
	tk := task(w, "adam", args{"title": "Nákup", "space": "family", "due": "2027-01-02T10:00", "remind_before": []int{}})
	create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{60}})
	w.SetClock("2027-01-02 09:00")
	tick(w)
	if !slices.ContainsFunc(p.sent, func(m ops.PushMessage) bool { return m.Title == "Nákup" }) {
		t.Errorf("sent: %+v", p.sent)
	}
}

// F2: the hourly job takes no second connection while it holds one, and the
// reminders go out after it.
func TestHourlyPlanningNeedsOneConnection(t *testing.T) {
	w := famtest.New(t, catalog)
	cfg := w.Pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	w.Must(err)
	t.Cleanup(one.Close)
	w.Pool, w.Runner.Pool, w.Runner.Env.Pool = one, one, one
	p := connect(w)
	create(w, "adam", args{"title": "Kroužek", "start": "2027-01-02T10:00", "space": "family", "remind_before": []int{60}})
	run := func() {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := (&notify.Worker{Runner: w.Runner}).Tick(short); err != nil || short.Err() != nil {
			t.Fatal("the worker waited for a connection: ", err, short.Err())
		}
	}
	run()
	w.SetClock("2027-01-02 09:00")
	run()
	if len(p.sent) != 1 || p.sent[0].Title != "Kroužek" {
		t.Errorf("sent: %+v", p.sent)
	}
}

// F4: quiet hours over and the Hub back a moment later: the reminder of the
// task and the one of its blocked time are one, whichever is looked at first.
func TestOneReminderAfterTheQuietHours(t *testing.T) {
	for _, x := range []struct {
		name   string
		putOff bool // the task was put off by the quiet hours before the Hub stopped
		locked string
	}{{"event first", false, "task"}, {"event first, task put off", true, "task"}, {"task first, put off", true, "event"}} {
		t.Run(x.name, func(t *testing.T) {
			w := famtest.New(t, catalog)
			p := connect(w)
			tk := task(w, "adam", args{"title": "Daně", "due": "2027-01-03T10:00", "remind_before": []int{185}})
			ev := create(w, "adam", args{"todo_id": tk.ID, "remind_before": []int{185}})
			tick(w)
			if x.putOff {
				_, err := w.Pool.Exec(ctx, `UPDATE notices SET not_before=$2 WHERE object_id=$1`, tk.ID, famtest.Local(t, "2027-01-03 07:00"))
				w.Must(err)
			}
			w.SetClock("2027-01-03 07:05")
			held, err := w.Pool.Begin(ctx)
			w.Must(err)
			defer func() { _ = held.Rollback(ctx) }()
			other := map[string]string{"task": tk.ID, "event": ev.ID}[x.locked]
			_, err = held.Exec(ctx, `SELECT 1 FROM notices WHERE object_id=$1 FOR UPDATE`, other)
			w.Must(err)
			tick(w)
			w.Must(held.Rollback(ctx))
			tick(w)
			var sent int
			w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM notices WHERE state='sent'`).Scan(&sent))
			if sent != 1 || len(p.sent) != 1 {
				t.Errorf("reminders: %d, phone: %+v", sent, p.sent)
			}
		})
	}
}

// G8: what a range unfolds to is bounded; what is kept is the earliest, in the
// same order, and a list cut short says so.
func TestBoundedOccurrences(t *testing.T) {
	w := famtest.New(t, catalog)
	// Created against the order of their starts, so the bound has to sort.
	create(w, "adam", args{"title": "Pozdější", "start": "2027-01-04T12:00", "repeat": args{"freq": "daily"}})
	create(w, "adam", args{"title": "Dřívější", "start": "2027-01-04T08:00", "repeat": args{"freq": "daily"}})
	create(w, "adam", args{"title": "Dlouhá", "start": "2027-01-03", "end": "2027-01-06"})
	window := calendar.Window{From: recur.Date{Year: 2027, Month: 1, Day: 4}, To: recur.Date{Year: 2027, Month: 1, Day: 11}, Loc: famtest.Prague}
	read := func(fn func(c *ops.Call) error) {
		t.Helper()
		w.Must(w.Runner.Within(ctx, w.IDs["adam"], "event_list", "", ops.Read, fn))
	}
	names := func(list []calendar.Event) (out []string) {
		for _, ev := range list {
			out = append(out, ev.Start+" "+ev.Title)
		}
		return out
	}
	var all, some []calendar.Event
	var days map[recur.Date][]calendar.Event
	var whole, wholeDays bool
	read(func(c *ops.Call) (err error) {
		all, whole, err = calendar.Read(ctx, c, window, calendar.Filter{})
		return err
	})
	if !whole || len(all) != 15 {
		t.Fatalf("all: %v %v", whole, names(all))
	}
	calendar.SetMaxOccurrences(t, 4)
	read(func(c *ops.Call) (err error) {
		if some, whole, err = calendar.Read(ctx, c, window, calendar.Filter{}); err != nil {
			return err
		}
		days, wholeDays, err = calendar.Days(ctx, c, window, calendar.Filter{}, 2)
		return err
	})
	if whole || !slices.Equal(names(some), names(all[:4])) {
		t.Errorf("cut: %v %v", whole, names(some))
	}
	first, last := days[window.From], days[window.To.AddDays(-1)]
	if wholeDays || !slices.Equal(names(first), []string{"2027-01-03 Dlouhá", "2027-01-04T08:00 Dřívější"}) ||
		!slices.Equal(names(last), []string{"2027-01-10T08:00 Dřívější", "2027-01-10T12:00 Pozdější"}) {
		t.Errorf("days: %v %v %v", wholeDays, names(first), names(last))
	}
}
