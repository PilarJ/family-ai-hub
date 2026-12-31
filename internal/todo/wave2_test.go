package todo_test

import (
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/todo"
)

// A phone taken away while its button waits for the task no longer counts.
func TestPhoneRemovedWhileItsButtonWaits(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	button := p.take()[0].Actions[0].ID
	device := famtest.Do[notify.Setup](w, "adam", "notify_setup", nil).Devices[0].ID

	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer tx.Rollback(ctx) //nolint:errcheck
	_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE`, s.ID)
	w.Must(err)
	done := make(chan error, 1)
	go func() {
		_, err := famtest.Try[any](w, "panel", "notice_act", args{"action": button})
		done <- err
	}()
	waiting(w, 1)
	removed := make(chan error, 1)
	go func() {
		_, err := famtest.Try[any](w, "adam", "notify_device_remove", args{"id": device})
		removed <- err
	}()
	waiting(w, 2)
	w.Must(tx.Commit(ctx))
	// The press came first and is finished, then the phone goes.
	w.Must(<-done)
	w.Must(<-removed)
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); got.Status != todo.Done {
		t.Errorf("the task is %s", got.Status)
	}
}

// A button of a phone that is gone does nothing.
func TestButtonOfARemovedPhone(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phones{}
	pair(w, "adam", p)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "space": "family", "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	button := p.take()[0].Actions[0].ID
	device := famtest.Do[notify.Setup](w, "adam", "notify_setup", nil).Devices[0].ID
	famtest.Do[any](w, "adam", "notify_device_remove", args{"id": device})
	if _, err := famtest.Try[any](w, "panel", "notice_act", args{"action": button}); domain.AsError(err).Code != domain.ErrNotFound.Code {
		t.Errorf("the button of a removed phone: %v", err)
	}
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); got.Status != todo.Open {
		t.Errorf("the task is %s", got.Status)
	}
}

// waiting returns when so many wait for a lock.
func waiting(w *famtest.World, many int) {
	w.T.Helper()
	for range 100 {
		var n int
		w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n))
		if n >= many {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	w.T.Fatal("nobody waits")
}

// Reminders of what is done or of a module that is off take no places in the inbox.
func TestInboxPlacesOfFinishedTasks(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "20:00"})
	done := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Hotovo", "due": "20:00"})
	w.SetClock("2026-12-30 20:00")
	tick(w)
	famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": done.ID})
	_, err := w.Pool.Exec(ctx, `INSERT INTO notices(object_id,principal_id,kind,occurrence,key,at,exact,state,created_at)
		SELECT $1,$2,'todo','','x'||i,$3,true,'sent',$3 FROM generate_series(1,250) i`, done.ID, w.IDs["adam"].Principal.ID, w.Clock().Add(time.Second))
	w.Must(err)
	if in := inbox(w, "adam"); len(in) != 1 || in[0].Title != "Koš" {
		t.Fatalf("%d in the inbox", len(in))
	}
	w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, false))
	if in := inbox(w, "adam"); len(in) != 0 {
		t.Errorf("%d in the inbox with the module off", len(in))
	}
	w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, true))
	if n := famtest.Do[map[string]int](w, "adam", "notice_confirm", nil)["confirmed"]; n != 1 {
		t.Errorf("confirmed %d", n)
	}
}

// An interval has one open occurrence, also when an older one than the
// reopened waits.
func TestReopenBesideAnOlderOpenOne(t *testing.T) {
	w := famtest.New(t, catalog)
	first := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Filtr", "due": "2026-12-30", "repeat": args{"freq": "daily"}})
	var second string
	w.Must(w.Pool.QueryRow(ctx, `SELECT object_id FROM todos WHERE series_id=$1 AND due_date='2026-12-31'`, first.SeriesID).Scan(&second))
	done := famtest.Do[todo.Saved](w, "adam", "todo_complete", args{"id": second})
	famtest.Do[todo.Saved](w, "adam", "todo_update", args{"id": second, "version": done.Version, "scope": "all", "repeat": args{"freq": "after_done", "after_days": 30}})
	w.Refused("adam", "todo_reopen", args{"id": second}, domain.ErrStateConflict)
	if open := famtest.Do[todo.List](w, "adam", "todo_list", args{"query": "Filtr"}).Items; len(open) != 1 {
		t.Fatalf("%d open", len(open))
	}
}

// A reminder being delivered at the very moment its occurrence is taken away
// is not lost from the history.
func TestOccurrenceToldMeanwhileIsKept(t *testing.T) {
	w := famtest.New(t, catalog)
	s := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2026-12-31T10:00", "remind_before": []int{840}, "repeat": args{"freq": "weekly"}})
	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer tx.Rollback(ctx) //nolint:errcheck
	_, err = tx.Exec(ctx, `UPDATE notices SET state='sent', sent_at=now() WHERE object_id=$1`, s.ID)
	w.Must(err)
	done := make(chan error, 1)
	go func() {
		_, err := famtest.Try[any](w, "adam", "todo_update", args{"id": s.ID, "version": s.Version, "scope": "all", "due": "2027-01-02T10:00"})
		done <- err
	}()
	waiting(w, 1)
	w.Must(tx.Commit(ctx))
	w.Must(<-done)
	if got := famtest.Do[todo.Saved](w, "adam", "todo_get", args{"id": s.ID}); got.Status != todo.Cancelled {
		t.Errorf("the task is %s", got.Status)
	}
}

// What a series should have announced while the Hub was off is shown as
// missed; a lead time that had passed when somebody wrote the task down is not.
func TestSeriesAfterALongOutage(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Koš", "due": "2026-12-31T10:00", "repeat": args{"freq": "weekly"}})
	var prepared int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM todos`).Scan(&prepared))
	w.SetClock("2027-06-01 12:00")
	tick(w)
	var past, missed int
	w.Must(w.Pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE EXISTS(SELECT 1 FROM notices n WHERE n.object_id=t.object_id AND n.state='missed'))
		FROM todos t WHERE due_at<$1`, w.Clock()).Scan(&past, &missed))
	if past <= prepared || missed != past {
		t.Fatalf("%d of %d past occurrences are missed, %d were prepared before", missed, past, prepared)
	}
	old := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Dávno", "due": "13:00", "remind_before": []int{120}})
	tick(w)
	for _, n := range inbox(w, "adam") {
		if n.RecordID == old.ID {
			t.Error("a reminder whose time had passed when it was entered is announced")
		}
	}
}
