package docs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/docs"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

// allow narrows the tools of a person; the database is what operations read.
func allow(w *famtest.World, who string, tools ...string) {
	w.T.Helper()
	w.IDs[who].Principal.AllowedTools = tools
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs[who].Principal.ID, tools)
	w.Must(err)
}

func answer(w *famtest.World, who, op string, a args) string {
	w.T.Helper()
	raw, err := json.Marshal(famtest.Do[any](w, who, op, a))
	w.Must(err)
	return string(raw)
}

func TestExportKeepsNumbersMasked(t *testing.T) {
	w := famtest.New(t, catalog)
	pass(w, nil)
	var out bytes.Buffer
	w.Must(core.Export(ctx, w.Runner, w.IDs["adam"], &out))
	if strings.Contains(out.String(), number) || !strings.Contains(out.String(), "•••• 1098") {
		t.Errorf("%s", out.String())
	}
}

func TestReferencesNeedTheirReadTool(t *testing.T) {
	w := famtest.New(t, catalog)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "appliance", "name": "Sušička", "space": "family"})
	inv := famtest.Do[docs.DocSaved](w, "adam", "doc_create", args{"type": "invoice", "title": "Účtenka od sušičky",
		"about": car.ID, "space": "family"})
	s := warranty(w, args{"asset": car.ID, "invoice": inv.ID, "valid_to": "2027-02-15", "space": "family"})

	allow(w, "bara", "warranty_get", "doc_list", "agenda_get")
	got := answer(w, "bara", "warranty_get", args{"id": s.Warranty.ID})
	for _, hidden := range []string{inv.ID, "Účtenka", car.ID} {
		if strings.Contains(got, hidden) {
			t.Errorf("warranty_get tells %q: %s", hidden, got)
		}
	}
	if got := answer(w, "bara", "agenda_get", args{"date": "2027-02-01", "days": 30}); strings.Contains(got, s.Warranty.ID) {
		t.Errorf("agenda tells a warranty without warranty_list: %s", got)
	}
	if got := answer(w, "bara", "doc_list", nil); strings.Contains(got, car.ID) {
		t.Errorf("doc_list: %s", got)
	}

	// A replacement by somebody without the card keeps the link of the paper.
	allow(w, "bara", "doc_replace", "doc_get")
	next := famtest.Do[docs.DocSaved](w, "bara", "doc_replace", args{"id": inv.ID})
	if next.About != nil {
		t.Errorf("%+v", next.About)
	}
	if count(w, `SELECT count(*) FROM object_links WHERE from_id=$1 AND to_id=$2 AND relation='about'`, next.ID, car.ID) != 1 {
		t.Error("the link to the card was lost")
	}
}

func TestSharingTakenBackLeavesNoNameInTheTask(t *testing.T) {
	w := famtest.New(t, catalog)
	s := warranty(w, args{"name": "Sluchátka", "valid_to": "2027-02-15", "space": "family"})
	task := famtest.Do[todo.Todo](w, "adam", "warranty_task", args{"id": s.Warranty.ID})
	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_update", args{"id": s.Warranty.ID, "space": "private"})
	for op, a := range map[string]args{"todo_get": {"id": task.ID}, "todo_list": {}, "record_find": {"query": "sluchátka"},
		"record_history": {"id": task.ID}} {
		if got := answer(w, "bara", op, a); strings.Contains(got, "Sluchátka") || strings.Contains(got, s.Warranty.ID) {
			t.Errorf("%s: %s", op, got)
		}
	}
}

// Nine in the morning stays nine on the day the clocks change.
func TestReminderOnTheDayOfTheTimeChange(t *testing.T) {
	w := famtest.New(t, catalog)
	d := pass(w, args{"valid_to": "2027-03-28", "lead_days": []int{0}})
	s := warranty(w, args{"name": "Pračka", "valid_to": "2027-03-28", "lead_days": []int{0}})
	want := famtest.Local(t, "2027-03-28 09:00")
	for _, at := range []*time.Time{d.Reminder.At, s.Reminder.At} {
		if at == nil || !at.Equal(want) {
			t.Errorf("planned at %v, want %v", at, want)
		}
	}
}

// phone is Home Assistant with one phone that may be out of reach.
type phone struct {
	mu   sync.Mutex
	down bool
	sent []ops.PushMessage
}

func (p *phone) PushServices(context.Context) (ops.Phones, error) {
	return ops.Phones{Instance: "home", Services: []string{"mobile_app_adam"}}, nil
}

func (p *phone) Push(_ context.Context, m ops.PushMessage) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		return errors.New("down")
	}
	p.sent = append(p.sent, m)
	return nil
}

// A message that still waits for the phone does not survive the correction of
// its date into the past.
func TestCorrectedDateStopsTheWaitingMessage(t *testing.T) {
	w := famtest.New(t, catalog)
	p := &phone{}
	w.Runner.Env.Push = p
	dev := famtest.Do[notify.Device](w, "adam", "notify_device_add", args{"service": "mobile_app_adam"})
	code := p.sent[0].Body[strings.LastIndex(p.sent[0].Body, " ")+1:]
	famtest.Do[notify.Verified](w, "adam", "notify_device_verify", args{"id": dev.ID, "code": code})
	p.sent = nil

	s := warranty(w, args{"name": "Pračka", "valid_to": "2027-02-15", "lead_days": []int{30}})
	p.down = true
	w.SetClock("2027-01-16 09:01")
	inbox(w, "adam")
	famtest.Do[docs.WarrantySaved](w, "adam", "warranty_update", args{"id": s.Warranty.ID, "valid_to": "2027-01-20"})
	p.down = false
	w.Advance(5 * time.Minute)
	inbox(w, "adam")
	if len(p.sent) != 0 {
		t.Errorf("the old plan reached the phone: %+v", p.sent)
	}
}
