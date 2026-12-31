package panel_test

import (
	"encoding/json"
	"strings"
	"testing"

	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/modules"
	"familyhub/internal/panel"
	"familyhub/internal/todo"
)

type args = famtest.Args

func task(w *famtest.World, who, title, due, space string, more ...any) todo.Saved {
	w.T.Helper()
	in := args{"title": title, "space": space}
	if due != "" {
		in["due"] = due
	}
	for i := 0; i+1 < len(more); i += 2 {
		in[more[i].(string)] = more[i+1]
	}
	return famtest.Do[todo.Saved](w, who, "todo_create", in)
}

func read(w *famtest.World) panel.Summary {
	w.T.Helper()
	return famtest.Do[panel.Summary](w, "panel", "panel_summary", nil)
}

func text(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestNothingPublishedIsNotZero(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	task(w, "adam", "Vynést koš", "2026-12-30", "family")
	s := read(w)
	if s.Tasks != nil || s.Shopping != nil || s.Service != nil || s.Calendar || s.Energy || s.Payments30d != nil || s.MemoriesToday != nil {
		t.Fatalf("unpublished parts must be null: %s", text(t, s))
	}
	if s.Space != "family" || s.Today != "2026-12-30" || s.TimeZone != "Europe/Prague" {
		t.Fatalf("%+v", s)
	}
}

func TestOnlyPanelAccounts(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	for _, who := range []string{"adam", "dite", "cizi", "hlas"} {
		w.Refused(who, "panel_summary", nil, domain.ErrForbidden)
	}
}

func TestCountsAndPrivacy(t *testing.T) {
	w := famtest.New(t, modules.Catalog) // Wednesday 30 December 2026, 19:00
	w.Publish("panel", domain.ModTodo)
	w.SetClock("2026-12-29 10:00")
	task(w, "adam", "Včerejší", "2026-12-29", "family")
	w.SetClock("2026-12-30 07:00")
	task(w, "adam", "Ranní", "2026-12-30T08:00", "family")
	w.SetClock("2026-12-30 19:00")
	task(w, "adam", "Večerní", "2026-12-30T22:00", "family")
	task(w, "adam", "Celý den", "2026-12-30", "family")
	task(w, "adam", "Zítřejší", "2026-12-31", "family")
	task(w, "adam", "Bez termínu", "", "family")
	task(w, "adam", "Tajný dárek", "2026-12-30", "private:adam")
	task(w, "adam", "Rodičovské", "2026-12-30", "rodice")
	task(w, "adam", "Citlivé", "2026-12-30", "family", "quiet", true)
	s := read(w)
	if s.Tasks == nil || s.Tasks.Today != 3 || s.Tasks.Overdue != 2 || len(s.Tasks.Items) != 6 || !s.Tasks.CanAdd {
		t.Fatalf("today 3, overdue 2, six items: %s", text(t, s.Tasks))
	}
	if got := s.Tasks.NextDue; got == nil || !got.Equal(famtest.Local(t, "2026-12-30 22:00")) {
		t.Fatalf("next due %v", got)
	}
	for _, secret := range []string{"Tajný", "Rodičovské", "Citlivé"} {
		if strings.Contains(text(t, s), secret) {
			t.Errorf("%s reached the panel", secret)
		}
	}
	// After the evening task the next term is tomorrow's start of day.
	w.SetClock("2026-12-30 23:00")
	if got := read(w).Tasks.NextDue; got == nil || !got.Equal(famtest.Local(t, "2026-12-31 00:00")) {
		t.Fatalf("next due %v", got)
	}
}

func TestSwitchedOffModuleDisappears(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModTodo)
	w.Publish("panel", domain.ModLists)
	_, err := w.Pool.Exec(t.Context(), `UPDATE settings SET value = value || '{"todo":false}' WHERE key='modules'`)
	w.Must(err)
	s := read(w)
	if s.Tasks != nil || s.Shopping == nil {
		t.Fatalf("%s", text(t, s))
	}
}

func TestShoppingAndTicking(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	added := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []any{args{"text": "dvě mléka"}}})
	gifts := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Dárky", "space": "private:adam"})
	famtest.Do[lists.Added](w, "adam", "list_item_add", args{"list": gifts.ID, "items": []any{args{"text": "drak"}}})
	other := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Drogerie", "space": "family"})
	famtest.Do[lists.Added](w, "adam", "list_item_add", args{"list": other.ID, "items": []any{args{"text": "mýdlo"}}})

	// One published list shows only that one.
	_, err := w.Pool.Exec(t.Context(), `INSERT INTO publications(principal_id,module,object_id,created_by) VALUES($1,'lists',$2,$3)`,
		w.IDs["panel"].Principal.ID, added.ListID, w.IDs["adam"].Principal.ID)
	w.Must(err)
	s := read(w)
	if s.Shopping == nil || s.Shopping.Open != 1 || s.Shopping.AddTo != added.ListID || len(s.Shopping.Lists) != 1 {
		t.Fatalf("%s", text(t, s.Shopping))
	}
	for _, secret := range []string{"drak", "Dárky", "mýdlo"} {
		if strings.Contains(text(t, s), secret) {
			t.Errorf("%s reached the panel", secret)
		}
	}
	item := s.Shopping.Items[0]
	famtest.Do[lists.Changed](w, "panel", "list_item_check", args{"ids": []string{item.ID}, "version": item.Version, "request_id": "k1"})
	s = read(w)
	if s.Shopping.Open != 0 || s.Shopping.Items[0].State != lists.Bought {
		t.Fatalf("%s", text(t, s.Shopping))
	}
	famtest.Do[lists.Changed](w, "panel", "list_item_uncheck", args{"ids": []string{item.ID}})
	if read(w).Shopping.Open != 1 {
		t.Fatal("not returned")
	}
}

func TestPanelCompletesOnlyWhatIsShared(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModTodo)
	shared := task(w, "adam", "Koš", "2026-12-30", "family")
	private := task(w, "adam", "Dárek", "2026-12-30", "private:adam")
	w.Refused("panel", "todo_complete", args{"id": private.ID}, domain.ErrNotFound)
	w.Refused("panel", "todo_complete", args{"id": shared.ID, "version": shared.Version + 1}, domain.ErrVersionConflict)
	famtest.Do[todo.Saved](w, "panel", "todo_complete", args{"id": shared.ID, "version": shared.Version, "request_id": "r"})
	famtest.Do[todo.Saved](w, "panel", "todo_complete", args{"id": shared.ID, "version": shared.Version, "request_id": "r"})
	var actor string
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT p.name FROM audit a JOIN principals p ON p.id=a.principal_id WHERE a.operation='todo.complete' AND a.outcome='ok'`).Scan(&actor))
	if actor != "panel" {
		t.Fatalf("audited as %s", actor)
	}
	// Everybody's own share cannot be ticked by a panel.
	each := task(w, "adam", "Uklidit pokoj", "2026-12-30", "family", "assignees", []string{"adam", "bara"}, "everyone", true)
	w.Refused("panel", "todo_complete", args{"id": each.ID}, domain.ErrInvalid)
}

func TestServiceNumbersAreApart(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModAssets)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Octavia", "space": "family", "vin": "TMBXXXXXXXXXXXXXX"})
	secret := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "bike", "name": "Moje kolo"})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": car.ID, "work": "výměna oleje", "next_date": "2027-01-10"})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": secret.ID, "work": "servis", "next_date": "2027-01-10"})
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": car.ID, "kind": "stk", "valid_to": "2027-01-15"})
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": car.ID, "kind": "insurance", "valid_to": "2027-03-01"})
	s := read(w)
	if s.Service == nil || s.Service.Due30 != 1 || s.Service.Expiring30 != 1 || len(s.Service.Items) != 3 {
		t.Fatalf("%s", text(t, s.Service))
	}
	if strings.Contains(text(t, s), "kolo") || strings.Contains(text(t, s), "TMBX") {
		t.Fatal("private asset or vehicle number reached the panel")
	}
}

// Z59: the panel shows the same term as the Hub, and names the task that
// already says it.
func TestPanelServiceTermIsTheRealOne(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModAssets)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Octavia", "space": "family"})
	famtest.Do[any](w, "adam", "asset_reading_add", args{"asset": car.ID, "value": 10100})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": car.ID, "work": "brzdy", "next_date": "2027-03-01", "lead_days": 90})
	famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": car.ID, "work": "rozvody", "next_km": 10000, "next_date": "2027-06-01"})
	s := read(w)
	today := w.Clock().In(famtest.Prague).Format("2006-01-02")
	if s.Service.Due30 != 1 {
		t.Errorf("due in 30 days: %s", text(t, s.Service))
	}
	for _, i := range s.Service.Items {
		if strings.HasPrefix(i.Title, "rozvody") && i.Date != today {
			t.Errorf("belt: %s", i.Date)
		}
	}
	w.Publish("panel", domain.ModTodo)
	tasks := read(w)
	for _, i := range tasks.Service.Items {
		if i.TaskID == "" || !strings.Contains(text(t, tasks.Tasks), i.TaskID) {
			t.Errorf("term without its task: %s / %s", text(t, i), text(t, tasks.Tasks))
		}
	}
}

// Z74: a task moved to another day stands beside the term, not instead of it.
func TestPanelKeepsTheTermBesideAMovedTask(t *testing.T) {
	w := famtest.New(t, modules.Catalog)
	w.Publish("panel", domain.ModAssets)
	w.Publish("panel", domain.ModTodo)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Octavia", "space": "family"})
	p := famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", args{"asset": car.ID, "work": "brzdy", "next_date": "2027-01-10", "lead_days": 30}).Plan
	moved := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": p.TodoID})
	famtest.Do[any](w, "adam", "todo_update", args{"id": moved.ID, "version": moved.Version, "due": "2027-01-20"})
	s := read(w)
	if len(s.Service.Items) != 1 {
		t.Fatalf("%s", text(t, s.Service))
	}
	if i := s.Service.Items[0]; i.TaskID != "" || i.Date != "2027-01-10" || i.Title != "brzdy – Octavia (termín údržby)" {
		t.Errorf("%s", text(t, i))
	}
}
