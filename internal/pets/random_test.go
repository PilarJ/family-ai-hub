package pets_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/pets"
	"familyhub/internal/todo"
)

// said is what the last report about a record claims.
type said struct {
	state, who, note string
	at               time.Time
}

type rec struct {
	id, typ, slot, day, state, who, note, task string
	at                                         time.Time
	extra, auto                                bool
}

type job struct {
	id, status, due, doneOn, typ, slot string
}

type walk struct {
	t     *testing.T
	w     *famtest.World
	r     *rand.Rand
	seed  uint64
	now   time.Time
	steps []string
	model map[string]said
	// completed is what finishing each task claimed.
	completed map[string]said
	last      func() // the last change that went through, sent once more
	ok        int
}

func (k *walk) fail(format string, a ...any) {
	k.t.Helper()
	k.t.Fatalf("seed %d: %s\n%s", k.seed, fmt.Sprintf(format, a...), strings.Join(k.steps, "\n"))
}

func (k *walk) pass(d time.Duration) {
	k.w.Advance(d)
	k.now = k.now.Add(d)
}

func (k *walk) note(format string, a ...any) {
	k.steps = append(k.steps, k.now.Format("01-02 15:04:05.000 ")+fmt.Sprintf(format, a...))
}

// do runs an operation; only a refusal the rules know is let through.
func (k *walk) do(who, op string, a args) (json.RawMessage, bool) {
	k.t.Helper()
	k.note("%s %s %v", who, op, a)
	a["request_id"] = fmt.Sprintf("s%d-%d", k.seed, len(k.steps))
	done := map[string]bool{}
	for _, j := range k.tasks() {
		done[j.id] = j.status == todo.Done
	}
	out, err := famtest.Try[json.RawMessage](k.w, who, op, a)
	if err != nil {
		for _, ok := range []*domain.Error{domain.ErrStateConflict, domain.ErrInvalid, domain.ErrNotFound, domain.ErrForbidden, domain.ErrVersionConflict} {
			if errors.Is(err, ok) {
				k.note("  refused: %v", err)
				return nil, false
			}
		}
		k.fail("%s: %v", op, err)
	}
	k.ok++
	k.closed(who, done)
	k.last = func() {
		before := k.snapshot()
		again, err := famtest.Try[json.RawMessage](k.w, who, op, a)
		if err != nil || !sameJSON(again, out) || k.snapshot() != before {
			k.fail("repeated %s wrote again: %v", op, err)
		}
	}
	return out, true
}

// closed notes who finished a task and when, however they did it: by ticking
// it, by reporting the care or by making the plan. A record written again from
// the task says just that.
func (k *walk) closed(who string, before map[string]bool) {
	for _, j := range k.tasks() {
		if j.status != todo.Done || before[j.id] {
			continue
		}
		at := k.now.Truncate(time.Microsecond)
		if k.now.In(famtest.Prague).Format("2006-01-02") != j.doneOn {
			at = famtest.Local(k.t, j.doneOn+" 12:00")
		}
		k.completed[j.id] = said{state: pets.Done, who: k.w.IDs[who].Principal.ID, at: at}
	}
}

// sameJSON compares answers; a stored one may order its fields differently.
func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func (k *walk) records() (out []rec) {
	rows, err := k.w.Pool.Query(context.Background(), `SELECT object_id::text, type, slot, on_day::text, state, actor_id::text, note,
		coalesce(todo_id::text,''), at, extra, auto FROM pet_logs WHERE state<>'void' ORDER BY on_day, slot, extra, at, note, pet_id`)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var r rec
		k.w.Must(rows.Scan(&r.id, &r.typ, &r.slot, &r.day, &r.state, &r.who, &r.note, &r.task, &r.at, &r.extra, &r.auto))
		out = append(out, r)
	}
	k.w.Must(rows.Err())
	return out
}

func (k *walk) tasks() (out []job) {
	rows, err := k.w.Pool.Query(context.Background(), `SELECT t.object_id::text, t.status, coalesce(t.due_date::text,''),
		coalesce(t.done_on::text,''), pl.type, pl.slot FROM todos t JOIN objects o ON o.id=t.object_id AND o.deleted_at IS NULL
		JOIN object_links l ON l.from_id=t.object_id AND l.relation='about' JOIN pet_plans pl ON pl.object_id=l.to_id ORDER BY t.due_date, pl.slot, o.created_at, t.status, t.occurrence, o.id`)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var j job
		k.w.Must(rows.Scan(&j.id, &j.status, &j.due, &j.doneOn, &j.typ, &j.slot))
		out = append(out, j)
	}
	k.w.Must(rows.Err())
	return out
}

func (k *walk) snapshot() string { return fmt.Sprint(k.records(), k.tasks()) }

// check holds the rules after a step.
func (k *walk) check() {
	k.t.Helper()
	records, tasks := k.records(), k.tasks()
	one := map[string]string{}
	for _, r := range records {
		if r.slot != "" && !r.extra {
			key := r.typ + "/" + r.slot + "/" + r.day
			if one[key] != "" {
				k.fail("two records of %s", key)
			}
			one[key] = r.state
		}
		m, known := k.model[r.id]
		if !known && r.task != "" {
			// Written again from another task that had confirmed it too.
			if m, known = k.completed[r.task]; known {
				k.model[r.id] = m
			}
		}
		if !known || m.state != r.state || m.who != r.who || m.note != r.note || !m.at.Equal(r.at) {
			k.fail("record %s says %s by %s at %s %q, reported %+v", r.id, r.state, r.who, r.at.In(famtest.Prague), r.note, m)
		}
		if r.auto && r.task == "" {
			k.fail("record %s written by a task has none", r.id)
		}
	}
	for _, j := range tasks {
		for _, r := range records {
			if r.task == j.id && r.state != j.status {
				k.fail("record %s is %s, its task %s is %s", r.id, r.state, j.id, j.status)
			}
		}
		if j.status == todo.Done && one[j.typ+"/"+j.slot+"/"+j.doneOn] != pets.Done {
			k.fail("task %s done on %s, record %q", j.id, j.doneOn, one[j.typ+"/"+j.slot+"/"+j.doneOn])
		}
	}
}

func (k *walk) pick(list []string) string { return list[k.r.IntN(len(list))] }

func (k *walk) person() string { return k.pick([]string{"adam", "bara", "dite"}) }

// report sends pet_log and notes what it claimed.
func (k *walk) report() {
	a := args{"pet": "Rex", "type": "feeding", "part": k.pick([]string{"morning", "evening"})}
	state := pets.Done
	if k.r.IntN(3) == 0 {
		state = pets.Skipped
		a["state"] = state
	}
	local := k.now.In(famtest.Prague)
	at := k.now
	midnight := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, famtest.Prague)
	switch k.r.IntN(6) {
	case 0: // earlier today
		if minutes := local.Hour()*60 + local.Minute(); minutes > 0 {
			at = midnight.Add(time.Duration(k.r.IntN(minutes)) * time.Minute)
			a["at"] = at.Format("15:04")
		}
	case 1: // yesterday without a time stands for noon
		at = midnight.Add(-12 * time.Hour)
		a["at"] = at.Format("2006-01-02")
	}
	note := ""
	if k.r.IntN(3) == 0 {
		note = fmt.Sprintf("poznámka %d", len(k.steps))
		a["note"] = note
	}
	extra := k.r.IntN(6) == 0
	if extra {
		a["extra"] = true
	}
	who, tasks := k.person(), fmt.Sprint(k.tasks())
	before := map[string]rec{}
	for _, r := range k.records() {
		before[r.id] = r
	}
	raw, ok := k.do(who, "pet_log", a)
	if !ok {
		return
	}
	var out pets.Logged
	k.w.Must(json.Unmarshal(raw, &out))
	if extra && fmt.Sprint(k.tasks()) != tasks {
		k.fail("an extra portion changed the plan")
	}
	if !out.Existing {
		if old, ok := before[out.ID]; ok && old.state == pets.Done {
			k.fail("a care done was written over")
		}
		k.model[out.ID] = said{state: state, who: k.w.IDs[who].Principal.ID, note: note, at: at.Truncate(time.Microsecond)}
		if state == pets.Done && !extra {
			k.noneLeftOut(out.Record.Part, out.Record.Day.String())
		}
	}
}

// noneLeftOut: a care just reported as done leaves no task of it left out. The
// task of an ended plan is history. Where a series was moved or split so that two
// tasks fall on one day, finishing one of them confirms the care.
func (k *walk) noneLeftOut(slot, day string) {
	var left int
	k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pet_plans pl
		JOIN object_links l ON l.to_id=pl.object_id AND l.relation='about'
		JOIN todos t ON t.object_id=l.from_id AND t.status='skipped' AND t.due_date=$2::text::date
		WHERE pl.active AND pl.slot=$1 AND NOT EXISTS (SELECT 1 FROM object_links dl
			JOIN todos d ON d.object_id=dl.from_id AND d.status='done' AND d.done_on=t.due_date
			WHERE dl.to_id=pl.object_id AND dl.relation='about')`, slot, day).Scan(&left))
	if left > 0 {
		k.fail("task of %s left out right after the care was reported", day)
	}
}

// onTask runs one of the task operations and notes what completing claims.
func (k *walk) onTask() {
	soon := k.now.In(famtest.Prague).AddDate(0, 0, 1).Format("2006-01-02")
	tasks := slices.DeleteFunc(k.tasks(), func(j job) bool { return j.due > soon })
	if len(tasks) == 0 {
		return
	}
	j := tasks[k.r.IntN(len(tasks))]
	for range 3 { // mostly the open ones
		if j.status == todo.Open {
			break
		}
		j = tasks[k.r.IntN(len(tasks))]
	}
	who := k.pick([]string{"adam", "bara"})
	switch op := k.pick([]string{"todo_complete", "todo_complete", "todo_skip", "todo_reopen", "todo_reopen", "todo_cancel", "todo_update"}); op {
	case "todo_complete":
		before := k.records()
		if _, ok := k.do(who, op, args{"id": j.id}); !ok || j.status != todo.Open {
			return
		}
		day := k.now.In(famtest.Prague).Format("2006-01-02")
		claim := said{state: pets.Done, who: k.w.IDs[who].Principal.ID, at: k.now.Truncate(time.Microsecond)}
		for _, r := range before {
			if r.typ == j.typ && r.slot == j.slot && r.day == day && !r.extra {
				if r.state == pets.Skipped {
					k.model[r.id] = claim
				}
				return
			}
		}
		for _, r := range k.records() {
			if r.task == j.id {
				k.model[r.id] = claim
			}
		}
	case "todo_update":
		var version int
		k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT version FROM objects WHERE id=$1`, j.id).Scan(&version))
		a := args{"id": j.id, "version": version}
		if k.r.IntN(2) == 0 {
			a["due"] = k.now.In(famtest.Prague).AddDate(0, 0, k.r.IntN(3)).Format("2006-01-02") + "T" + k.pick([]string{"07:00", "18:00"})
		} else {
			a["scope"], a["repeat"] = k.pick([]string{"all", "future"}), args{"freq": "daily", "interval": 1 + k.r.IntN(2)}
		}
		k.do("adam", op, a)
	default:
		if _, ok := k.do(who, op, args{"id": j.id}); !ok || op == "todo_reopen" || j.status != todo.Open {
			return
		}
		for _, now := range k.tasks() {
			for _, r := range k.records() {
				if now.id == j.id && now.status == todo.Skipped && r.typ == j.typ && r.slot == j.slot && r.day == j.due && !r.extra && r.state == pets.Done {
					k.fail("%s left out the care recorded as done", op)
				}
			}
		}
	}
}

func (k *walk) plans() (ids []string) {
	rows, err := k.w.Pool.Query(context.Background(), `SELECT object_id::text FROM pet_plans WHERE active ORDER BY slot, object_id`)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var id string
		k.w.Must(rows.Scan(&id))
		ids = append(ids, id)
	}
	k.w.Must(rows.Err())
	return ids
}

// planned: a new plan asks for no care that is recorded already.
func (k *walk) planned(part string) {
	today := k.now.In(famtest.Prague).Format("2006-01-02")
	for _, r := range k.records() {
		for _, j := range k.tasks() {
			if r.slot == part && !r.extra && r.state == pets.Done && r.day == today && j.status == todo.Open && j.slot == part && j.due == today {
				k.fail("the new plan asks for a care recorded already")
			}
		}
	}
}

func (k *walk) step() {
	k.pass(time.Duration(k.r.IntN(3*3600*1000)) * time.Millisecond)
	ctx := context.Background()
	switch n := k.r.IntN(20); {
	case n < 6:
		k.report()
	case n < 12:
		k.onTask()
	case n < 14:
		if records := k.records(); len(records) > 0 {
			k.do(k.person(), "pet_log_remove", args{"id": records[k.r.IntN(len(records))].id})
		}
	case n < 15:
		if plans := k.plans(); len(plans) < 2 {
			part := k.pick([]string{"morning", "evening"})
			if _, ok := k.do("adam", "pet_plan_create", args{"type": "feeding", "part": part,
				"time": map[string]string{"morning": "07:00", "evening": "18:00"}[part], "repeat": args{"freq": "daily"}}); ok {
				k.planned(part)
			}
		} else if k.r.IntN(2) == 0 {
			k.do("adam", "pet_plan_remove", args{"id": plans[k.r.IntN(len(plans))]})
		}
	case n < 16: // the module is off for a while, then on again
		module := k.pick([]string{domain.ModPets, domain.ModTodo})
		k.note("module %s off", module)
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], module, false))
		k.check()
		k.onTask()
		k.check()
		k.report()
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], module, true))
		k.note("module %s on", module)
	case n < 18: // the Hub was down
		if k.r.IntN(2) == 0 {
			k.pass(time.Duration(20+k.r.IntN(50)) * time.Hour)
		}
		k.note("tick")
		k.w.Must((&notify.Worker{Runner: k.w.Runner}).Tick(ctx))
	default:
		if k.last != nil {
			k.note("repeat of the last change")
			k.last()
		}
	}
}

// Whatever order people do things in, one care of one day is confirmed at most
// once, says who did it and when, and agrees with the task of the plan.
func TestAnyOrderKeepsCareAndTasksOneFact(t *testing.T) {
	for _, seed := range []uint64{1, 4, 5, 8, 9, 31, 43, 95, 126, 138, 177, 185} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := famtest.New(t, catalog)
			rex(w)
			start := famtest.Local(t, "2026-12-30 06:00")
			w.SetClock("2026-12-30 06:00")
			k := &walk{t: t, w: w, r: rand.New(rand.NewPCG(seed, 46)), seed: seed, now: start, model: map[string]said{}, completed: map[string]said{}}
			k.pass(12345 * time.Millisecond)
			k.do("adam", "pet_plan_create", args{"type": "feeding", "part": "evening", "time": "18:00", "repeat": args{"freq": "daily"}})
			for range 60 {
				k.step()
				k.check()
			}
			if k.ok < 20 {
				k.fail("only %d changes went through", k.ok)
			}
		})
	}
}
