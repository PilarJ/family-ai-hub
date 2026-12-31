package assets_test

import (
	"bytes"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/home"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"

	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), assets.Ops())
)

type args = famtest.Args

func add(w *famtest.World, typ, name string, more args) assets.Asset {
	w.T.Helper()
	in := args{"type": typ, "name": name, "space": "family"}
	for k, v := range more {
		in[k] = v
	}
	return famtest.Do[assets.Asset](w, "adam", "asset_create", in)
}

func cars(w *famtest.World) (blue, red assets.Asset) {
	blue = add(w, "car", "Modrá Octavia", args{"aliases": []string{"modré auto"}, "make": "Škoda", "plate": "1AB 2345", "vin": "TMBXXXXXXXXXXXXXX"})
	red = add(w, "car", "Červená Fabie", args{"aliases": []string{"červené auto"}, "make": "Škoda"})
	return blue, red
}

func logIt(w *famtest.World, who string, in args) assets.LogSaved {
	w.T.Helper()
	return famtest.Do[assets.LogSaved](w, who, "service_log_create", in)
}

func last(w *famtest.World, asset, work string) assets.Last {
	w.T.Helper()
	return famtest.Do[assets.Last](w, "adam", "service_last", args{"asset": asset, "work": work})
}

func count(w *famtest.World, sql string, a ...any) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, sql, a...).Scan(&n))
	return n
}

func logCount(w *famtest.World) int {
	return count(w, `SELECT count(*) FROM objects WHERE kind='service_log' AND deleted_at IS NULL`)
}

func todos(w *famtest.World) []todo.Todo {
	w.T.Helper()
	return famtest.Do[todo.List](w, "adam", "todo_list", nil).Items
}

func job(w *famtest.World) {
	w.T.Helper()
	w.Advance(2 * 3600 * 1e9)
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
}

func plan(w *famtest.World, in args) assets.Plan {
	w.T.Helper()
	return *famtest.Do[assets.PlanSaved](w, "adam", "maintenance_plan_create", in).Plan
}

func getPlan(w *famtest.World, id string) assets.Plan {
	w.T.Helper()
	for _, p := range famtest.Do[assets.Plans](w, "adam", "maintenance_plan_list", args{"inactive": true}).Items {
		if p.ID == id {
			return p
		}
	}
	w.T.Fatal("plan is gone")
	return assets.Plan{}
}

// The second acceptance scenario: two cars, one name of work, two histories.
func TestTwoCarsOneWork(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, red := cars(w)
	logIt(w, "adam", args{"asset": "červené auto", "work": "výměna stěračů", "done_on": "2026-05-02"})

	s := logIt(w, "adam", args{"asset": "modrého auta", "work": "výměna předních stěračů"})
	if s.Status != "ok" || s.Record == nil || s.Record.AssetID != blue.ID || s.Record.Amount != nil || s.Record.Odometer != nil {
		t.Fatalf("by alias: %+v", s)
	}
	if n := count(w, `SELECT count(*) FROM maintenance_plans`) + len(todos(w)); n != 0 {
		t.Fatalf("a term was invented: %d", n)
	}
	if l := last(w, "Octavia", "stěrače"); l.Record == nil || l.Record.ID != s.Record.ID {
		t.Fatalf("last of the blue one: %+v", l)
	}
	if l := last(w, "Fabie", "stěrače"); l.Record == nil || l.Record.AssetID != red.ID || l.Record.DoneOn.String() != "2026-05-02" {
		t.Fatalf("last of the red one: %+v", l)
	}
	if l := last(w, "Fabie", "výměna oleje"); l.Status != "ok" || l.Record != nil {
		t.Fatalf("unknown work: %+v", l)
	}

	before := logCount(w)
	for _, ref := range []string{"", "auto", "Škoda", "zelené auto"} {
		q := logIt(w, "adam", args{"asset": ref, "work": "výměna stěračů", "done_on": "2026-12-29"})
		if q.Status != "question" || q.Record != nil || len(q.Question.Choices) != 2 {
			t.Fatalf("%q: %+v", ref, q)
		}
	}
	if logCount(w) != before {
		t.Fatal("a question wrote something")
	}
	if q := last(w, "auto", "stěrače"); q.Status != "question" {
		t.Fatalf("last of which: %+v", q)
	}

	// A record from the past never lowers a newer state.
	famtest.Do[assets.ReadingSaved](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 52000})
	logIt(w, "adam", args{"asset": blue.ID, "work": "výměna oleje", "done_on": "2026-03-01", "odometer": 41000, "amount": 2500, "currency": "CZK"})
	logIt(w, "adam", args{"asset": blue.ID, "work": "výměna pneumatik", "done_on": "2026-04-01", "amount": 100.5, "currency": "eur"})
	card := famtest.Do[assets.Card](w, "adam", "asset_get", args{"id": blue.ID})
	if len(card.Readings) != 1 || card.Readings[0].Value != 52000 || len(card.Costs) != 2 || len(card.Seen) != 3 {
		t.Fatalf("card: %+v %+v %v", card.Readings, card.Costs, card.Seen)
	}

	// The same request delivered twice writes once.
	in := args{"asset": "modré auto", "work": "výměna žárovky", "request_id": "r-1"}
	first, again := logIt(w, "adam", in), logIt(w, "adam", in)
	if first.Record.ID != again.Record.ID || count(w, `SELECT count(*) FROM service_logs WHERE work='výměna žárovky'`) != 1 {
		t.Fatal("repeated delivery made another record")
	}

	// A correction keeps what was there before.
	fixed := famtest.Do[assets.LogSaved](w, "adam", "service_log_update",
		args{"id": first.Record.ID, "work": "výměna pravé žárovky", "amount": 120, "currency": "CZK"})
	if fixed.Record.Work != "výměna pravé žárovky" {
		t.Fatalf("corrected: %+v", fixed.Record)
	}
	h := famtest.Do[assets.Logs](w, "adam", "service_log_list", args{"id": first.Record.ID})
	if len(h.Revisions) != 1 || h.Revisions[0].Value["work"] != "výměna žárovky" {
		t.Fatalf("history: %+v", h.Revisions)
	}
}

func TestWhoMaySee(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	private := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "bike", "name": "Moje kolo"})
	logIt(w, "adam", args{"asset": blue.ID, "work": "výměna stěračů"})

	w.Refused("cizi", "asset_get", args{"id": blue.ID}, domain.ErrNotFound)
	w.Refused("bara", "asset_get", args{"id": private.ID}, domain.ErrNotFound)
	w.Refused("dite", "asset_update", args{"id": blue.ID, "name": "x"}, domain.ErrForbidden)
	w.Refused("dite", "service_log_create", args{"asset": blue.ID, "work": "x"}, domain.ErrForbidden)
	if c := famtest.Do[assets.Card](w, "dite", "asset_get", args{"id": blue.ID}); c.Plate == "" {
		t.Fatal("the family reads the plate")
	}
	for _, who := range []string{"panel", "hlas"} {
		w.Refused(who, "asset_get", args{"id": blue.ID}, domain.ErrNotFound)
		w.Publish(who, domain.ModAssets)
		c := famtest.Do[assets.Card](w, who, "asset_get", args{"id": blue.ID})
		list := famtest.Do[assets.List](w, who, "asset_list", nil)
		if c.Plate != "" || c.VIN != "" || len(c.Seen) != 0 || len(list.Items) != 2 || list.Items[0].Plate+list.Items[1].Plate != "" {
			t.Fatalf("%s: %+v %+v", who, c.Asset, list)
		}
		var out bytes.Buffer
		w.Must(core.Export(ctx, w.Runner, w.IDs[who], &out))
		if strings.Contains(out.String(), "2345") {
			t.Fatalf("%s: plate in the export", who)
		}
		w.Refused(who, "asset_get", args{"id": private.ID}, domain.ErrNotFound)
	}
	if found := famtest.Do[struct{ Items []domain.SearchHit }](w, "hlas", "record_find", args{"query": "TMBXXXXXXXXXXXXXX"}); len(found.Items) != 0 {
		t.Fatalf("searchable VIN: %+v", found)
	}
	// Voice writes a finished record into what was published for it.
	if s := logIt(w, "hlas", args{"asset": "modrého auta", "work": "doplnění ostřikovačů"}); s.Record == nil {
		t.Fatalf("voice: %+v", s)
	}
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("bara", "service_log_create", args{"asset": blue.ID, "work": "x"}, domain.ErrNotFound)
}

// The third acceptance scenario after the task is done; two parents doing it at
// once is tested through the web and REST handlers.
func TestCompletingMovesThePlan(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "every_months": 12, "next_date": "2026-12-30", "every_km": 15000, "next_km": 1000})
	famtest.Do[assets.ReadingSaved](w, "adam", "asset_reading_add", args{"asset": blue.ID, "value": 2000})
	job(w)
	open := todos(w)
	if len(open) != 1 || open[0].Title != "výměna oleje – Modrá Octavia" || getPlan(w, p.ID).TodoID != open[0].ID {
		t.Fatalf("one task for both conditions: %+v", open)
	}
	famtest.Do[any](w, "bara", "todo_complete", args{"id": open[0].ID})
	got := getPlan(w, p.ID)
	if logCount(w) != 1 || got.State.DueOn == nil || got.State.DueOn.String() != "2027-12-30" || got.TodoID != "" || got.State.DueKm != nil {
		t.Fatalf("one record, one next term: %d %+v", logCount(w), got)
	}
	// The kilometres of that day were not said: the state is unknown, not zero.
	if got.Condition != "unknown" || !strings.Contains(got.Info, "neznámý stav") || len(todos(w)) != 0 {
		t.Fatalf("unknown: %s %s", got.Condition, got.Info)
	}
	// Adding them to the record counts the next threshold from it.
	rec := famtest.Do[assets.Logs](w, "adam", "service_log_list", args{"asset": blue.ID}).Items[0]
	famtest.Do[assets.LogSaved](w, "adam", "service_log_update", args{"id": rec.ID, "odometer": 2000})
	if got = getPlan(w, p.ID); got.State.DueKm == nil || *got.State.DueKm != 17000 || got.Condition != "ok" {
		t.Fatalf("counted from the record: %+v", got)
	}

	// Reopening keeps a record somebody completed by hand and writes no second.
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": open[0].ID})
	if logCount(w) != 1 || getPlan(w, p.ID).TodoID != open[0].ID {
		t.Fatal("the edited record must stay and the plan wait for the task")
	}
	famtest.Do[any](w, "adam", "todo_complete", args{"id": open[0].ID})
	if logCount(w) != 1 || getPlan(w, p.ID).TodoID != "" {
		t.Fatalf("completed again: %d records", logCount(w))
	}
}

func TestReopenTakesBackTheUntouchedRecord(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna oleje", "next_date": "2026-12-30", "every_months": 12})
	task := todos(w)[0]
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task.ID})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": task.ID})
	got := getPlan(w, p.ID)
	if logCount(w) != 0 || got.TodoID != task.ID || got.State.DueOn.String() != "2026-12-30" || len(todos(w)) != 1 {
		t.Fatalf("taken back: %d %+v", logCount(w), got)
	}
}

func TestLinkingATask(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "výměna stěračů", "next_date": "2026-12-30", "every_months": 12})
	task := todos(w)[0]
	s := logIt(w, "adam", args{"asset": blue.ID, "work": "výměna předních stěračů"})
	if len(s.OpenTasks) != 1 || s.OpenTasks[0].ID != task.ID || getPlan(w, p.ID).TodoID != task.ID {
		t.Fatalf("offer: %+v", s)
	}
	linked := famtest.Do[assets.LogSaved](w, "adam", "service_log_update", args{"id": s.Record.ID, "todo_id": task.ID})
	got := getPlan(w, p.ID)
	if linked.Record.TodoID != task.ID || logCount(w) != 1 || len(todos(w)) != 0 || got.State.DueOn.String() != "2027-12-30" {
		t.Fatalf("linked: %d %+v", logCount(w), got)
	}

	// In one go.
	p2 := plan(w, args{"asset": blue.ID, "work": "mytí", "next_date": "2026-12-30", "every_months": 1})
	task = todos(w)[0]
	done := logIt(w, "adam", args{"asset": blue.ID, "work": "mytí", "todo_id": task.ID, "done_by": "myčka"})
	if done.Record.TodoID != task.ID || logCount(w) != 2 || len(todos(w)) != 0 || getPlan(w, p2.ID).State.DueOn.String() != "2027-01-30" {
		t.Fatalf("in one go: %+v", done.Record)
	}
	w.Refused("adam", "service_log_create", args{"asset": blue.ID, "work": "mytí", "todo_id": task.ID}, domain.ErrStateConflict)
}

func TestSeasonalLateDoesNotMoveAutumn(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	p := plan(w, args{"asset": blue.ID, "work": "přezutí", "fixed_dates": []string{"04-01", "11-01"}})
	if p.State.DueOn.String() != "2027-04-01" || len(todos(w)) != 0 {
		t.Fatalf("first term: %+v", p.State)
	}
	w.SetClock("2027-04-01 08:00")
	job(w)
	task := todos(w)
	if len(task) != 1 {
		t.Fatalf("spring: %+v", task)
	}
	w.SetClock("2027-05-20 18:00")
	famtest.Do[any](w, "adam", "todo_complete", args{"id": task[0].ID})
	if got := getPlan(w, p.ID); got.State.DueOn.String() != "2027-11-01" {
		t.Fatalf("autumn: %+v", got.State)
	}
}

func TestJobRaisesOneTaskOnce(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	plan(w, args{"asset": blue.ID, "work": "revize", "next_date": "2027-01-10", "lead_days": 5})
	if len(todos(w)) != 0 {
		t.Fatal("too early")
	}
	w.SetClock("2027-01-06 08:00")
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := (&notify.Worker{Runner: w.Runner}).Tick(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	job(w)
	open := todos(w)
	if len(open) != 1 || open[0].DueDate.String() != "2027-01-10" {
		t.Fatalf("%+v", open)
	}
	// A skipped task is not made again.
	famtest.Do[any](w, "adam", "todo_skip", args{"id": open[0].ID})
	job(w)
	if len(todos(w)) != 0 {
		t.Fatal("came back")
	}
}

// house is a Home Assistant with one approved odometer.
type house struct {
	mu    sync.Mutex
	value float64
	stale bool
	w     *famtest.World
}

func (h *house) Aliases(context.Context, *domain.Identity) ([]domain.HomeState, error) {
	return []domain.HomeState{{Alias: "tachometr"}}, nil
}

func (h *house) Read(_ context.Context, _ *domain.Identity, alias string) (domain.HomeState, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return domain.HomeState{Alias: alias, Value: strconv.FormatFloat(h.value, 'f', -1, 64), Unit: "km", MeasuredAt: h.w.Clock(), Stale: h.stale}, nil
}

func TestSensorAndUnknownState(t *testing.T) {
	w := famtest.New(t, catalog)
	h := &house{value: 9000, stale: true, w: w}
	w.Runner.Env.Home = h
	w.Refused("adam", "asset_create", args{"type": "car", "name": "A", "odometer_alias": "cizi"}, domain.ErrInvalid)
	a := add(w, "car", "Auto se senzorem", args{"odometer_alias": "tachometr"})
	p := plan(w, args{"asset": a.ID, "work": "výměna oleje", "next_km": 10000})
	job(w)
	if got := getPlan(w, p.ID); got.Condition != "unknown" || len(todos(w)) != 0 {
		t.Fatalf("stale sensor: %+v", got)
	}
	h.value, h.stale = 10050, false
	job(w)
	if got := getPlan(w, p.ID); got.Condition != "due" || len(todos(w)) != 1 {
		t.Fatalf("over the threshold: %+v", got)
	}
}

func TestExpiriesDueAndAgenda(t *testing.T) {
	w := famtest.New(t, catalog)
	blue, _ := cars(w)
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": blue.ID, "kind": "stk", "valid_to": "2027-01-15"})
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": blue.ID, "kind": "insurance", "valid_to": "2027-08-01"})
	famtest.Do[assets.ExpirySaved](w, "adam", "asset_expiry_set", args{"asset": blue.ID, "kind": "stk", "valid_to": "2027-01-20"})
	plan(w, args{"asset": blue.ID, "work": "revize", "next_date": "2027-01-10"})
	due := famtest.Do[assets.Due](w, "adam", "asset_due", nil)
	if due.ServicesCount != 1 || due.ExpiriesCount != 1 || due.Expiries[0].ValidTo.String() != "2027-01-20" {
		t.Fatalf("due: %+v", due)
	}
	titles := func(who string) (out []string) {
		for _, it := range famtest.Do[agenda.Day](w, who, "agenda_get", args{"days": 31}).Notices {
			out = append(out, it.Title)
		}
		return out
	}
	if got := titles("adam"); !slices.Equal(got, []string{"revize – Modrá Octavia", "STK – Modrá Octavia"}) {
		t.Fatalf("agenda: %v", got)
	}
	if got := titles("panel"); len(got) != 0 {
		t.Fatalf("panel unpublished: %v", got)
	}
	w.Publish("panel", domain.ModAssets)
	if got := titles("panel"); len(got) != 2 {
		t.Fatalf("panel: %v", got)
	}
}

// F2 of the fifth review: the job that reads a sensor takes no second
// connection while it holds one.
func TestSensorJobNeedsOneConnection(t *testing.T) {
	w := famtest.New(t, catalog)
	cfg := w.Pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	w.Must(err)
	t.Cleanup(one.Close)
	w.Pool, w.Runner.Pool, w.Runner.Env.Pool = one, one, one
	entities := []home.Entity{{Alias: "tachometr", EntityID: "sensor.km", Label: "Tachometr"}}
	w.Runner.Env.Home = home.NewService(home.ServiceConfig{Pool: one, Live: func() []home.Entity { return entities }})
	var space string
	w.Must(one.QueryRow(t.Context(), `INSERT INTO spaces(kind,slug,name) VALUES('home','home','home') RETURNING id`).Scan(&space))
	_, err = one.Exec(t.Context(), `INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`, space, w.IDs["adam"].Principal.ID)
	w.Must(err)
	w.IDs["adam"].Access = append(w.IDs["adam"].Access,
		domain.Access{Space: domain.Space{ID: space, Kind: domain.SpaceHome, Slug: "home"}, Role: domain.RoleHomeAdmin})
	_, err = one.Exec(t.Context(), `INSERT INTO home_states(alias,value,unit,measured_at,fetched_at,entity_id)
		VALUES('tachometr','10050','km',$1,$1,'sensor.km')`, w.Clock())
	w.Must(err)
	add(w, "car", "Auto se senzorem", args{"odometer_alias": "tachometr"})
	short, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := (&notify.Worker{Runner: w.Runner}).Tick(short); err != nil || short.Err() != nil {
		t.Fatal("the worker waited for a connection: ", err, short.Err())
	}
}
