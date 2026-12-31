package notify_test

import (
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

func TestOwnerSetsWhenAReminderIsMissed(t *testing.T) {
	w := famtest.New(t, ops.NewCatalog(notify.Ops(), todo.Ops()))
	args := famtest.Args{"minutes": 30}
	w.Refused("bara", "notify_late_set", args, domain.ErrForbidden)
	w.Refused("dite", "notify_late_set", args, domain.ErrForbidden)
	w.Refused("panel", "notify_late_set", args, domain.ErrForbidden)
	w.Refused("adam", "notify_late_set", famtest.Args{"minutes": 1}, domain.ErrInvalid)
	if s := famtest.Do[notify.Setup](w, "adam", "notify_late_set", args); s.LateMinutes != 30 {
		t.Fatalf("owner sees %d", s.LateMinutes)
	}
	if s := famtest.Do[notify.Setup](w, "bara", "notify_setup", nil); s.LateMinutes != 0 {
		t.Fatalf("others see %d", s.LateMinutes)
	}
	famtest.Do[todo.Saved](w, "adam", "todo_create", famtest.Args{"title": "Pozdě", "due": "19:10"})
	w.SetClock("2026-12-30 20:00")
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(t.Context()))
	in := famtest.Do[notify.Inbox](w, "adam", "notice_list", nil)
	if len(in.Items) != 1 || in.Items[0].State != "missed" {
		t.Fatalf("inbox: %+v", in.Items)
	}
}
