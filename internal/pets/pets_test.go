package pets_test

import (
	"context"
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
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

var catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), pets.Ops())

type args = famtest.Args

func rex(w *famtest.World) pets.Card {
	w.T.Helper()
	return famtest.Do[pets.Card](w, "adam", "pet_create", args{"name": "Rex", "species": "pes"})
}

func feed(w *famtest.World, who string, in args) pets.Logged {
	w.T.Helper()
	a := args{"pet": "Rex", "type": "feeding", "part": "evening"}
	for k, v := range in {
		a[k] = v
	}
	return famtest.Do[pets.Logged](w, who, "pet_log", a)
}

func dinner(w *famtest.World, who string) pets.PartStatus {
	w.T.Helper()
	s := famtest.Do[pets.Status](w, who, "pet_status", args{"pet": "Rex", "type": "feeding", "part": "evening"})
	if len(s.Items) != 1 {
		w.T.Fatalf("status: %+v", s)
	}
	return s.Items[0]
}

func count(w *famtest.World, sql string, a ...any) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(context.Background(), sql, a...).Scan(&n))
	return n
}

func openTasks(w *famtest.World) []todo.Todo {
	return famtest.Do[todo.List](w, "adam", "todo_list", nil).Items
}

// "Did Rex get dinner?" tells done, left out and not known apart.
func TestStatusNeverGuesses(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	if s := dinner(w, "adam"); s.State != pets.Unknown {
		t.Fatalf("no record: %+v", s)
	}
	out := famtest.Do[pets.Status](w, "bara", "pet_status", args{"type": "feeding", "part": "evening"})
	if text := out.Text(); !strings.Contains(text, "nevím") || strings.Contains(text, "ne,") {
		t.Errorf("unknown is said as %q", text)
	}
	feed(w, "bara", args{"state": "skipped"})
	if s := dinner(w, "adam"); s.State != pets.Skipped || s.Who != "Bára" {
		t.Fatalf("left out: %+v", s)
	}
	feed(w, "adam", args{"extra": true})
	if s := dinner(w, "adam"); s.State != pets.Done || s.Who != "Adam" {
		t.Fatalf("given later: %+v", s)
	}
	w.SetClock("2026-12-31 08:00")
	if s := dinner(w, "adam"); s.State != pets.Unknown {
		t.Fatalf("a new day: %+v", s)
	}
	w.Refused("adam", "pet_log", args{"type": "feeding"}, domain.ErrInvalid)
	w.Refused("adam", "pet_log", args{"type": "walk", "at": "2027-01-05"}, domain.ErrInvalid)
}

// Two members confirm one feeding at the same time.
func TestTwoConfirmOneFeeding(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	var wg sync.WaitGroup
	got := make([]pets.Logged, 2)
	errs := make([]error, 2)
	for i, who := range []string{"adam", "bara"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = famtest.Try[pets.Logged](w, who, "pet_log", args{"type": "feeding", "part": "evening"})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		w.Must(err)
	}
	if got[0].Existing == got[1].Existing || got[0].Record.ID != got[1].Record.ID {
		t.Fatalf("one record: %+v %+v", got[0], got[1])
	}
	if n := count(w, `SELECT count(*) FROM pet_logs`); n != 1 {
		t.Fatalf("%d records", n)
	}
	more := feed(w, "bara", args{"extra": true, "note": "přidala jsem"})
	if more.Existing || count(w, `SELECT count(*) FROM pet_logs`) != 2 {
		t.Fatalf("extra portion: %+v", more)
	}
	// A repeated request is answered, not written again.
	a := feed(w, "adam", args{"extra": true, "request_id": "r1"})
	b := feed(w, "adam", args{"extra": true, "request_id": "r1"})
	if a.Record.ID != b.Record.ID || count(w, `SELECT count(*) FROM pet_logs`) != 3 {
		t.Fatal("repeated request wrote twice")
	}
}

// A task of the entered plan and the record are one fact, whichever comes first.
func TestPlanTaskAndRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	w.SetClock("2026-12-30 08:00")
	plan := famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
		"repeat": args{"freq": "daily"}, "assignees": []string{"adam"}})
	if plan.Plan.Repeats == "" {
		t.Errorf("plan: %+v", plan)
	}
	today := func() todo.Todo {
		for _, x := range openTasks(w) {
			if x.DueDate != nil && x.DueDate.String() == "2026-12-30" {
				return x
			}
		}
		return todo.Todo{}
	}
	task := today()
	if task.ID == "" {
		t.Fatal("no task for today")
	}
	// Feeding tomorrow cannot be ticked today.
	for _, x := range openTasks(w) {
		if x.DueDate != nil && x.DueDate.String() == "2026-12-31" {
			w.Refused("adam", "todo_complete", args{"id": x.ID}, domain.ErrInvalid)
		}
	}
	w.SetClock("2026-12-30 18:05")
	// A child logs it; the parent's task is done with it.
	got := feed(w, "dite", args{"note": "plná miska"})
	if got.Existing || got.Record.Who != "Dítě" || got.Record.TodoID != task.ID || got.Record.Note != "plná miska" {
		t.Fatalf("by log: %+v", got.Record)
	}
	if x := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": task.ID}); x.Status != todo.Done {
		t.Fatalf("task: %s", x.Status)
	}
	// Taking the completion back takes the record the completion wrote.
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task.ID})
	if s := dinner(w, "adam"); s.State != pets.Unknown {
		t.Fatalf("after reopening: %+v", s)
	}
	// Completing the task writes the record.
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task.ID})
	s := dinner(w, "adam")
	if s.State != pets.Done || s.Who != "Adam" || len(s.Records) != 1 {
		t.Fatalf("by task: %+v", s)
	}
	// Correcting the record opens the task again.
	famtest.Do[pets.Removed](w, "adam", "pet_log_remove", args{"id": s.Records[0].ID})
	if x := today(); x.ID != task.ID || dinner(w, "adam").State != pets.Unknown {
		t.Fatalf("after removing: %+v", x)
	}
	// Skipping the task is a confirmation that it was left out.
	famtest.Do[any](w, "adam", "todo_skip", args{"id": task.ID})
	if s := dinner(w, "adam"); s.State != pets.Skipped || s.Who != "Adam" {
		t.Fatalf("skipped: %+v", s)
	}
	famtest.Do[pets.Removed](w, "adam", "pet_plan_remove", args{"id": plan.Plan.ID})
	if len(openTasks(w)) != 0 || len(famtest.Do[pets.Card](w, "adam", "pet_get", args{"id": pet.ID}).Plans) != 0 {
		t.Fatal("plan still alive")
	}
}

func TestRightsDevicesAndModule(t *testing.T) {
	w := famtest.New(t, catalog)
	pet := rex(w)
	w.Refused("cizi", "pet_status", args{"pet": "Rex"}, domain.ErrNotFound)
	w.Refused("cizi", "pet_get", args{"id": pet.ID}, domain.ErrNotFound)
	w.Refused("dite", "pet_update", args{"id": pet.ID, "version": pet.Version, "name": "x"}, domain.ErrForbidden)
	w.Refused("dite", "pet_stock_set", args{"name": "granule", "quantity": 1}, domain.ErrForbidden)
	// A shared device sees nothing until it is published.
	w.Refused("panel", "pet_status", args{"pet": "Rex"}, domain.ErrNotFound)
	w.Refused("panel", "pet_log", args{"type": "walk"}, domain.ErrNotFound)
	w.Publish("panel", domain.ModPets)
	w.Publish("hlas", domain.ModPets)
	feed(w, "panel", args{"note": "soukromá poznámka"})
	heard := famtest.Do[pets.Status](w, "hlas", "pet_status", args{"pet": "Rex"})
	if len(heard.Items) != 1 || heard.Items[0].State != pets.Done || heard.Items[0].Records[0].Note != "" {
		t.Fatalf("voice: %+v", heard)
	}
	famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "date": "2027-01-10", "remind_days": 7})
	if k := famtest.Do[pets.Card](w, "panel", "pet_get", args{"id": pet.ID}); len(k.Terms) != 0 {
		t.Fatalf("panel sees terms: %+v", k.Terms)
	}
	// Quiet animals are never on a shared device.
	famtest.Do[pets.Card](w, "adam", "pet_create", args{"name": "Micka", "quiet": true})
	if l := famtest.Do[pets.List](w, "panel", "pet_list", nil); len(l.Items) != 1 {
		t.Fatalf("panel list: %s", l.Text())
	}
	// Removed rights.
	_, err := w.Pool.Exec(context.Background(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("bara", "pet_log", args{"pet": "Rex", "type": "walk"}, domain.ErrNotFound)
	_, err = w.Pool.Exec(context.Background(), `UPDATE settings SET value=jsonb_set(value,'{pets}','false') WHERE key='modules'`)
	w.Must(err)
	w.Runner = ops.NewRunner(w.Runner.Env, catalog)
	w.Refused("adam", "pet_status", args{"pet": "Rex"}, domain.ErrForbidden)
}

func TestTermsAndStock(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	k := famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "date": "2027-01-10", "remind_days": 7})
	if len(k.Terms) != 1 || k.Terms[0].Days != 11 || k.Terms[0].ConfirmedBy != "Adam" || len(openTasks(w)) != 1 {
		t.Fatalf("term: %+v %d", k.Terms, len(openTasks(w)))
	}
	k = famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "date": "2027-02-01", "remind_days": 7})
	if x := openTasks(w); len(x) != 1 || x[0].DueDate.String() != "2027-02-01" {
		t.Fatalf("moved: %+v", x)
	}
	famtest.Do[pets.Card](w, "adam", "pet_term_set", args{"label": "vzteklina", "remove": true})
	if len(openTasks(w)) != 0 {
		t.Fatal("reminder stays")
	}
	famtest.Do[pets.Card](w, "adam", "pet_stock_set", args{"name": "granule", "quantity": 3, "unit": "kg", "low_at": 1})
	k = famtest.Do[pets.Card](w, "adam", "pet_stock_set", args{"name": "granule", "quantity": 0.5})
	if len(k.Stock) != 1 || !k.Stock[0].Low || k.Stock[0].Amount() != "0,5 kg" {
		t.Fatalf("stock: %+v", k.Stock)
	}
	day := famtest.Do[agenda.Day](w, "adam", "agenda_get", nil)
	if len(day.Notices) != 1 || !strings.Contains(day.Notices[0].Title, "granule") {
		t.Fatalf("agenda: %+v", day.Notices)
	}
}

// The same with a plan: two confirmations, one completed task, one record.
func TestTwoConfirmOnePlannedFeeding(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	w.SetClock("2026-12-30 08:00")
	famtest.Do[pets.PlanSaved](w, "adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00",
		"repeat": args{"freq": "daily"}})
	w.SetClock("2026-12-30 18:05")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, who := range []string{"adam", "bara"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = famtest.Try[pets.Logged](w, who, "pet_log", args{"type": "feeding", "part": "evening"})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		w.Must(err)
	}
	if count(w, `SELECT count(*) FROM pet_logs WHERE state='done' AND todo_id IS NOT NULL`) != 1 ||
		count(w, `SELECT count(*) FROM pet_logs`) != 1 || count(w, `SELECT count(*) FROM todos WHERE status='done'`) != 1 {
		t.Fatal("not one fact")
	}
}

// Parents hear once when a stock falls to its threshold, again only after it
// was refilled.
func TestLowStockReminder(t *testing.T) {
	w := famtest.New(t, catalog)
	rex(w)
	set := func(quantity float64) {
		t.Helper()
		famtest.Do[pets.Card](w, "adam", "pet_stock_set", args{"name": "granule", "quantity": quantity, "unit": "kg", "low_at": 1})
		w.Advance(time.Minute)
	}
	heard := func(who string) (n int) {
		t.Helper()
		w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
		for _, x := range famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items {
			if x.Title == "Dochází: granule" && x.Body == "Rex: zbývá 0,5 kg." {
				n++
			}
		}
		return n
	}
	sent := func() int { return count(w, `SELECT count(*) FROM notices WHERE state='planned'`) }
	set(3)
	if sent() != 0 {
		t.Fatal("told while there is enough")
	}
	set(0.5)
	if sent() != 2 || heard("adam") != 1 || heard("bara") != 1 || heard("dite") != 0 {
		t.Fatal("the parents hear once")
	}
	set(0.5)
	if sent() != 0 {
		t.Fatal("told again without a refill")
	}
	set(3)
	set(0.5)
	if sent() != 2 {
		t.Fatalf("after a refill: %d", sent())
	}
	// A parent whose right was taken away hears nothing.
	_, err := w.Pool.Exec(context.Background(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(context.Background()))
	if n := count(w, `SELECT count(*) FROM notices WHERE state='cancelled'`); n != 1 {
		t.Fatalf("revoked parent: %d cancelled", n)
	}
}
