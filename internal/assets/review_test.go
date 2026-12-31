package assets_test

import (
	"testing"
	"time"

	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5"
)

// hold locks one record in a transaction of its own, as another change would.
func hold(w *famtest.World, id string) (pgx.Tx, uint32) {
	w.T.Helper()
	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	w.T.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE`, id)
	w.Must(err)
	return tx, tx.Conn().PgConn().PID()
}

// start runs an operation aside and waits until it stands behind pid's lock.
func start(w *famtest.World, pid uint32, who, op string, in args) <-chan error {
	w.T.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := famtest.Try[any](w, who, op, in)
		done <- err
	}()
	for range 500 {
		if count(w, `SELECT count(*) FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))`, pid) > 0 {
			return done
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.T.Fatal("the operation did not wait")
	return nil
}

func free(w *famtest.World, id string) bool {
	w.T.Helper()
	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE NOWAIT`, id)
	return err == nil
}

// Linking a task takes its series first, as completing it does.
func TestLinkingLocksTheSeriesFirst(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Umýt auto", "space": "family", "about": blue.ID,
		"due": "2027-01-04", "repeat": args{"freq": "weekly"}})
	task := todos(w)[0]
	var series string
	w.Must(w.Pool.QueryRow(ctx, `SELECT series_id::text FROM todos WHERE object_id=$1`, task.ID).Scan(&series))

	tx, pid := hold(w, series)
	done := start(w, pid, "adam", "service_log_create", args{"asset": blue.ID, "work": "mytí", "todo_id": task.ID})
	if !free(w, task.ID) || !free(w, blue.ID) {
		t.Error("the task or the car is held while the series is awaited")
	}
	w.Must(tx.Commit(ctx))
	w.Must(<-done)
}

// A record somebody corrects while the task is being reopened stays.
func TestReopenReadsTheRecordUnderItsLock(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	task := todos(w)[0]
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task.ID})

	tx, pid := hold(w, blue.ID) // a correction of the record holds the car first
	done := start(w, pid, "adam", "todo_reopen", args{"id": task.ID})
	_, err := tx.Exec(ctx, `UPDATE service_logs SET odometer=1234, auto=false`)
	w.Must(err)
	w.Must(tx.Commit(ctx))
	w.Must(<-done)
	if logCount(w) != 1 {
		t.Fatal("the corrected record was deleted")
	}
}

func allow(w *famtest.World, who string, tools ...string) {
	w.T.Helper()
	var list any
	if len(tools) > 0 {
		list = tools
	}
	_, err := w.Pool.Exec(ctx, `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs[who].Principal.ID, list)
	w.Must(err)
}

// A link, a history or a sum is told only with the right to read its target.
func TestLinksAndPartsFollowTheRightsOfTheirTargets(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	secret := famtest.Do[todo.Saved](w, "adam", "todo_create", args{"title": "Tajný dárek", "about": blue.ID, "due": "2027-01-04"}).Todo
	s := logIt(w, "adam", args{"asset": blue.ID, "work": "leštění", "amount": 500, "currency": "CZK", "todo_id": secret.ID})
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": blue.ID, "kind": "stk", "valid_to": "2027-01-15"})

	seen := func(who string) (log, plan string) {
		t.Helper()
		logs := famtest.Do[assets.Logs](w, who, "service_log_list", args{"asset": blue.ID}).Items
		plans := famtest.Do[assets.Plans](w, who, "maintenance_plan_list", nil).Items
		return logs[0].TodoID, plans[0].TodoID
	}
	if log, plan := seen("adam"); log != secret.ID || plan == "" || s.Record.TodoID != secret.ID || getPlan(w, p.ID).TodoID == "" {
		t.Fatalf("the owner: %q %q", log, plan)
	}
	if log, plan := seen("bara"); log != "" || plan == "" {
		t.Fatalf("somebody else's private task: %q %q", log, plan)
	}
	// Published garage, unpublished tasks.
	w.Publish("panel", domain.ModAssets)
	if log, plan := seen("panel"); log != "" || plan != "" {
		t.Fatalf("panel: %q %q", log, plan)
	}

	card := func() assets.Card { return famtest.Do[assets.Card](w, "bara", "asset_get", args{"id": blue.ID}) }
	if c := card(); len(c.Logs) != 1 || len(c.Plans) != 1 || len(c.Expiries) != 1 || len(c.Costs) != 1 || c.Plans[0].TodoID == "" {
		t.Fatalf("with every tool: %+v", c)
	}
	allow(w, "bara", "asset_get")
	if c := card(); len(c.Logs)+len(c.Plans)+len(c.Expiries)+len(c.Costs) != 0 {
		t.Fatalf("the card alone: %+v", c)
	}
	allow(w, "bara", "asset_get", "service_log_list", "maintenance_plan_list")
	if c := card(); len(c.Logs) != 1 || c.Logs[0].PlanID != "" || c.Plans[0].TodoID != "" || len(c.Costs) != 0 {
		t.Fatalf("without the task and cost tools: %+v", c)
	}
	allow(w, "bara")
	_, err := w.Pool.Exec(ctx, `UPDATE settings SET value=jsonb_set(value,'{todo}','false') WHERE key='modules'`)
	w.Must(err)
	if log, plan := seen("adam"); log != "" || plan != "" {
		t.Fatalf("tasks switched off: %q %q", log, plan)
	}
}

// Fixed times of day stay what they are on the days the clocks move.
func TestLocalTimesAcrossTheClockChange(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	famtest.Do[assets.ReadingSaved](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 100, "date": "2026-10-25"})
	var at time.Time
	w.Must(w.Pool.QueryRow(ctx, `SELECT measured_at FROM asset_readings`).Scan(&at))
	if got := at.In(famtest.Prague).Format("15:04"); got != "12:00" {
		t.Errorf("reading of an older day at %s", got)
	}
	w.SetClock("2027-03-28 00:30")
	plan(w, args{"asset": blue.ID, "work": "revize", "next_date": "2027-03-28"})
	w.Must(w.Pool.QueryRow(ctx, `SELECT at FROM notices`).Scan(&at))
	if got := at.In(famtest.Prague).Format("15:04"); got != "09:00" {
		t.Errorf("reminder at %s", got)
	}
}
