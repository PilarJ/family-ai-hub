package energy_test

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/energy"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// walk is one random life of a house. What it sets is what the oracle knows:
// the simulation below goes minute by minute and shares no code with the plan.
type walk struct {
	t    *testing.T
	w    *famtest.World
	h    *house
	r    *rand.Rand
	seed uint64
	log  []string

	phases                    int
	breaker, maxGrid          float64 // 0 = not set
	usable, reserve, dischage float64
	load, soc                 float64 // < 0 = the sensor gives nothing
	phaseLoad                 [3]float64
	pv                        []float64 // per hour from origin; nil = gives nothing
	version                   int
	off                       map[string]bool
	tasks                     []string
	last                      args // the confirmation to repeat
	lastTask                  string
	accepted                  int
}

var origin = time.Date(2026, 12, 30, 0, 0, 0, 0, famtest.Prague)

func (k *walk) fatal(format string, a ...any) {
	k.t.Helper()
	k.t.Fatalf("seed %d: %s\n%s", k.seed, fmt.Sprintf(format, a...), strings.Join(k.log, "\n"))
}

func (k *walk) note(format string, a ...any) {
	k.log = append(k.log, k.w.Clock().In(famtest.Prague).Format("2. 1. 15:04:05.000 ")+fmt.Sprintf(format, a...))
}

func pick[T any](r *rand.Rand, v ...T) T { return v[r.IntN(len(v))] }

// refusedOnly lets a step fail only in the ways it may.
func (k *walk) refusedOnly(err error, may ...*domain.Error) bool {
	k.t.Helper()
	if err == nil {
		return false
	}
	if k.off[domain.ModEnergy] || k.off[domain.ModTodo] {
		may = append(may, domain.ErrForbidden)
	}
	for _, m := range may {
		if domain.AsError(err).Code == m.Code {
			k.log = append(k.log, "    refused: "+domain.AsError(err).Message)
			return true
		}
	}
	k.fatal("unexpected refusal: %v", err)
	return true
}

func (k *walk) series(values []float64) []any {
	var out []any
	for i, v := range values {
		at := origin.Add(time.Duration(i) * time.Hour)
		out = append(out, map[string]any{"start": at.Format(time.RFC3339), "end": at.Add(time.Hour).Format(time.RFC3339), "value": v})
	}
	return out
}

func (k *walk) sensors() {
	number := func(v float64) string {
		if v < 0 {
			return "unavailable"
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	k.load = pick(k.r, -1, 0, 0.4, 1.5, 3)
	k.soc = pick(k.r, -1, 30, 50, 80, 100.0)
	k.h.set("load", state{value: number(k.load), unit: "kW"})
	k.h.set("soc", state{value: number(k.soc), unit: "%"})
	for i, p := range []string{"l1", "l2", "l3"} {
		k.phaseLoad[i] = pick(k.r, 0, 0.3, 2.0)
		k.h.set(p, state{value: number(k.phaseLoad[i]), unit: "kW"})
	}
	k.pv = make([]float64, 200)
	buy := make([]float64, 200)
	for i := range k.pv {
		k.pv[i], buy[i] = pick(k.r, 0, 0, 0.5, 2.0), float64(1+k.r.IntN(9))
	}
	k.h.set("forecast", state{value: "0", unit: "kW", series: k.series(k.pv)})
	k.h.set("buy", state{value: "1", unit: "CZK/kWh", series: k.series(buy)})
	k.h.set("sell", state{value: "1", unit: "CZK/kWh", series: k.series(buy)})
}

func (k *walk) settings() {
	before := *k
	k.phases = pick(k.r, 1, 3, 3)
	k.breaker = pick(k.r, 0, 10, 16, 25.0)
	k.maxGrid = pick(k.r, 0, 1, 2.5, 5.0)
	k.usable = pick(k.r, 0, 2.5, 5, 14.0)
	k.reserve, k.dischage = 20, pick(k.r, 0.5, 2, 5.0)
	cfg := config(args{"phases": k.phases, "battery_usable_kwh": k.usable, "battery_reserve_pct": k.reserve, "battery_discharge_kw": k.dischage})
	delete(cfg, "breaker_a")
	if k.breaker > 0 {
		cfg["breaker_a"] = k.breaker
	}
	if k.maxGrid > 0 {
		cfg["max_import_kw"] = k.maxGrid
	}
	_, err := famtest.Try[energy.Stored](k.w, "adam", "energy_config_set", args{"version": k.version, "config": cfg})
	if k.refusedOnly(err) {
		k.phases, k.breaker, k.maxGrid, k.usable, k.dischage = before.phases, before.breaker, before.maxGrid, before.usable, before.dischage
		return
	}
	k.version++
}

type stored struct {
	task, appliance, name, phase, released string
	profile                                []energy.Segment
	minRun                                 int
	from, to                               time.Time
	due                                    *time.Time
	open                                   bool
	checked                                *int
	seq                                    int
}

func (k *walk) runs() []stored {
	rows, err := k.w.Pool.Query(ctx, `SELECT r.todo_id::text, r.appliance_id::text, o.title, r.phase, r.released, r.profile, r.min_run,
		r.starts_at, r.ends_at, t.due_at, t.status='open', r.config_version, r.seq FROM energy_runs r
		JOIN objects o ON o.id=r.appliance_id JOIN todos t ON t.object_id=r.todo_id ORDER BY r.todo_id, r.seq`)
	k.w.Must(err)
	defer rows.Close()
	var out []stored
	for rows.Next() {
		var s stored
		k.w.Must(rows.Scan(&s.task, &s.appliance, &s.name, &s.phase, &s.released, &s.profile, &s.minRun, &s.from, &s.to, &s.due,
			&s.open, &s.checked, &s.seq))
		out = append(out, s)
	}
	k.w.Must(rows.Err())
	return out
}

// draws is the load of a stored run during the minute beginning at t, the
// largest where the run begins within it.
func (s stored) draws(t time.Time) float64 {
	var minutes []float64
	for _, seg := range s.profile {
		for range seg.Minutes {
			minutes = append(minutes, seg.KW)
		}
	}
	for len(minutes) < s.minRun {
		minutes = append(minutes, minutes[len(minutes)-1])
	}
	var kw float64
	for i, v := range minutes {
		from := s.from.Add(time.Duration(i) * time.Minute)
		if from.Before(t.Add(time.Minute)) && from.Add(time.Minute).After(t) {
			kw = max(kw, v)
		}
	}
	return kw
}

// simulate checks the plan just accepted together with everything reserved:
// wherever it takes of the battery or loads a phase, the limits hold.
func (k *walk) simulate(id string) {
	now := k.w.Clock()
	var live []stored
	end := now
	for _, s := range k.runs() {
		if s.open && s.released == "" && s.to.After(now) {
			live = append(live, s)
			if s.to.After(end) {
				end = s.to
			}
		}
	}
	volts := 230.0
	limit := math.Inf(1)
	if k.breaker > 0 {
		limit = float64(k.phases) * k.breaker * volts / 1000
	}
	if k.maxGrid > 0 {
		limit = min(limit, k.maxGrid)
	}
	var energyLeft float64
	if k.soc >= 0 && !k.h.down.Load() {
		energyLeft = max(0, k.soc-k.reserve) / 100 * k.usable
	}
	known := k.load >= 0 && !k.h.down.Load()
	var drained float64
	var takes bool
	for t := now.Truncate(time.Minute); t.Before(end); t = t.Add(time.Minute) {
		var all, mine float64
		var phase, minePhase [3]float64
		for _, s := range live {
			kw := s.draws(t)
			all += kw
			on := s.phase
			if k.phases == 1 {
				on = "L1"
			}
			for p := range 3 {
				share := kw
				switch on {
				case "L1", "L2", "L3":
					if int(on[1]-'1') != p {
						share = 0
					}
				case "3f":
					share = kw / 3
				}
				phase[p] += share
				if s.task == id {
					minePhase[p] += share
				}
			}
			if s.task == id {
				mine += kw
			}
		}
		if k.breaker > 0 && k.phases == 3 {
			for p := range 3 {
				house := 0.0
				if !k.h.down.Load() {
					house = k.phaseLoad[p]
				}
				if minePhase[p] > 0 && house+phase[p] > k.breaker*volts/1000+1e-6 {
					k.fatal("phase L%d at %s: %.2f kW", p+1, t.In(famtest.Prague).Format("15:04"), house+phase[p])
				}
			}
		}
		if math.IsInf(limit, 1) {
			continue
		}
		base, sun := 0.0, 0.0
		if known {
			base = k.load
		}
		if hour := int(t.Sub(origin) / time.Hour); !k.h.down.Load() && hour < len(k.pv) {
			sun = k.pv[hour]
		}
		need := max(0, base+all-sun-limit)
		if mine > 0 && need > max(0, base+all-mine-sun-limit)+1e-9 {
			takes = true
			if need > k.dischage+1e-6 {
				k.fatal("battery power at %s: %.2f kW of %.2f", t.In(famtest.Prague).Format("15:04"), need, k.dischage)
			}
		}
		if all == 0 {
			need = min(need, k.dischage)
		}
		from := t
		if now.After(from) {
			from = now
		}
		drained += need * t.Add(time.Minute).Sub(from).Hours()
	}
	if takes && drained > energyLeft+1e-6 {
		k.fatal("energy: %.3f kWh of %.3f above the reserve", drained, energyLeft)
	}
}

// invariants hold after every step.
func (k *walk) invariants() {
	k.t.Helper()
	runs := k.runs()
	for i, a := range runs {
		if !a.open || a.released != "" {
			continue
		}
		for _, b := range runs[i+1:] {
			if b.open && b.released == "" && a.appliance == b.appliance && a.from.Before(b.to) && b.from.Before(a.to) {
				k.fatal("the appliance %s twice: %s and %s", a.name, a.from, b.from)
			}
		}
	}
	if k.off[domain.ModTodo] {
		return
	}
	at := func(t time.Time) string { return t.In(famtest.Prague).Format("2. 1. 15:04") }
	for _, id := range k.tasks {
		got := famtest.Do[todo.Todo](k.w, "adam", "todo_get", args{"id": id})
		var mine []stored
		for _, s := range runs {
			if s.task == id {
				mine = append(mine, s)
			}
		}
		if len(mine) == 0 {
			k.fatal("task %s lost its runs", id)
		}
		if mine[0].released != "" {
			if !strings.Contains(got.Info, "už neplatí") || strings.Contains(got.Info, "Odhad ceny") {
				k.fatal("released runs told as %q", got.Info)
			}
			continue
		}
		var want []string
		first := mine[0].from
		for _, s := range mine {
			want = append(want, s.name+" "+at(s.from)+"–"+at(s.to))
			if s.from.Before(first) {
				first = s.from
			}
		}
		if !strings.Contains(got.Info, strings.Join(want, ", ")) {
			k.fatal("task tells %q, stored %v", got.Info, want)
		}
		if mine[0].open && (mine[0].due == nil || !mine[0].due.Equal(first)) {
			k.fatal("term %v of the task, first run %v", mine[0].due, first)
		}
		if strings.Contains(got.Info, "Odhad ceny") && (mine[0].checked == nil || *mine[0].checked != k.version) {
			k.fatal("a price for other settings: %q", got.Info)
		}
	}
}

var washers = []string{"pračka", "sušička", "bojler"}

func (k *walk) profile() []args {
	var out []args
	for range 1 + k.r.IntN(3) {
		out = append(out, args{"minutes": pick(k.r, 7, 15, 37, 60, 95), "kw": pick(k.r, 0.2, 0.9, 2.0, 3.5)})
	}
	return out
}

func (k *walk) ask() args {
	names := []string{pick(k.r, washers...)}
	if k.r.IntN(3) == 0 {
		names = append(names, pick(k.r, washers...))
	}
	ask := args{"appliances": names}
	if k.r.IntN(2) == 0 {
		ask["deadline"] = k.w.Clock().Add(time.Duration(2+k.r.IntN(30)) * time.Hour).In(famtest.Prague).Format("2006-01-02T15:04")
	}
	return ask
}

func (k *walk) reserveStep() {
	ask := k.ask()
	quarter := func() string {
		return k.w.Clock().Truncate(15 * time.Minute).Add(time.Duration(1+k.r.IntN(40)) * 15 * time.Minute).In(famtest.Prague).Format(time.RFC3339)
	}
	switch k.r.IntN(4) {
	case 0: // any starts, most of them should be refused
		var starts []string
		for range ask["appliances"].([]string) {
			starts = append(starts, quarter())
		}
		slices.Sort(starts)
		ask["starts"] = starts
	case 1:
		ask["start"] = quarter()
	case 2: // what was shown
		a, err := famtest.Try[energy.Advice](k.w, "adam", "energy_plan", ask)
		if k.refusedOnly(err, domain.ErrNotFound, domain.ErrInvalid) || !a.Possible {
			return
		}
		w := pick(k.r, a.Best, a.Nearest)
		var starts []string
		for _, run := range w.Runs {
			starts = append(starts, run.Start.In(famtest.Prague).Format(time.RFC3339))
		}
		ask["starts"] = starts
		if k.r.IntN(4) == 0 {
			k.advance() // the person hesitates
		}
	}
	ask["request_id"] = fmt.Sprintf("s%d-%d", k.seed, len(k.log))
	k.note("remind %v", ask)
	r, err := famtest.Try[energy.Reminder](k.w, "adam", "energy_remind", ask)
	if k.refusedOnly(err, domain.ErrStateConflict, domain.ErrInvalid, domain.ErrNotFound) {
		return
	}
	k.accepted++
	k.tasks, k.last, k.lastTask = append(k.tasks, r.TodoID), ask, r.TodoID
	k.log = append(k.log, "    accepted: "+r.Message)
	// Without the load of the house a limit of the grid cannot be promised.
	if (k.load < 0 || k.h.down.Load()) && (k.maxGrid > 0 || k.breaker > 0) && !strings.Contains(r.Message, "neověřím") {
		k.fatal("promised without the load of the house: %s", r.Message)
	}
	k.simulate(r.TodoID)
}

func (k *walk) advance() {
	k.w.Advance(time.Duration(k.r.IntN(5400))*time.Second + time.Duration(k.r.IntN(1000))*time.Millisecond)
}

// onTask runs an operation on one of the tasks made so far.
func (k *walk) onTask(op string, more args, may ...*domain.Error) {
	if len(k.tasks) == 0 {
		return
	}
	in := args{"id": pick(k.r, k.tasks...)}
	for key, v := range more {
		in[key] = v
	}
	if op == "todo_update" {
		var version int
		k.w.Must(k.w.Pool.QueryRow(ctx, `SELECT version FROM objects WHERE id=$1`, in["id"]).Scan(&version))
		in["version"] = version
	}
	k.note("%s %v", op, in)
	_, err := famtest.Try[todo.Todo](k.w, "adam", op, in)
	k.refusedOnly(err, may...)
}

func (k *walk) step() {
	switch k.r.IntN(16) {
	case 0, 1, 2, 3:
		k.reserveStep()
	case 4:
		if k.last == nil {
			return
		}
		k.note("repeat the confirmation")
		r, err := famtest.Try[energy.Reminder](k.w, "adam", "energy_remind", k.last)
		if !k.refusedOnly(err, domain.ErrInvalid, domain.ErrStateConflict, domain.ErrNotFound) && r.TodoID != k.lastTask {
			k.fatal("a repeated request made another reminder")
		}
	case 5:
		due := k.w.Clock().Add(time.Duration(5+k.r.IntN(1500)) * time.Minute).In(famtest.Prague).Format("2006-01-02T15:04")
		if k.r.IntN(6) == 0 {
			due = due[:10]
		}
		k.onTask("todo_update", args{"due": due}, domain.ErrStateConflict, domain.ErrInvalid)
	case 6:
		k.onTask(pick(k.r, "todo_complete", "todo_cancel", "todo_skip"), nil, domain.ErrStateConflict)
	case 7:
		k.onTask("todo_reopen", nil, domain.ErrStateConflict)
	case 8:
		k.onTask("todo_update", args{"note": "poznámka"}, domain.ErrStateConflict)
	case 9:
		list, err := famtest.Try[energy.Records](k.w, "adam", "energy_appliance_list", nil)
		if k.refusedOnly(err) || len(list.Items) == 0 {
			return
		}
		a := pick(k.r, list.Items...)
		in := args{"id": a.ID, "name": a.Title, "phase": pick(k.r, "L1", "L2", "3f", ""), "profile": k.profile()}
		if k.r.IntN(3) == 0 {
			in["min_run_minutes"] = pick(k.r, 20, 90)
		}
		k.note("appliance %s: %v", a.Title, in)
		_, err = famtest.Try[energy.Record](k.w, "adam", "energy_appliance_update", in)
		k.refusedOnly(err)
	case 10:
		k.note("settings change")
		k.settings()
		k.log = append(k.log, fmt.Sprintf("    phases %d breaker %v max %v usable %v discharge %v", k.phases, k.breaker, k.maxGrid, k.usable, k.dischage))
	case 11:
		module := pick(k.r, domain.ModEnergy, domain.ModTodo)
		k.note("module %s off=%v", module, !k.off[module])
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], module, k.off[module]))
		k.off[module] = !k.off[module]
	case 12:
		k.h.down.Store(!k.h.down.Load() && k.r.IntN(2) == 0)
		k.note("Home Assistant down=%v", k.h.down.Load())
	case 13:
		k.sensors()
		k.note("sensors: load %v soc %v phases %v", k.load, k.soc, k.phaseLoad)
	default:
		k.advance()
		k.note("time passes")
	}
}

// Every accepted plan holds the limits of the house together with all that is
// reserved, whatever happened before.
func TestRandomLives(t *testing.T) {
	var accepted int
	// A fixed set, so that a failure repeats; 11, 42, 49 and 51 once promised the
	// energy the house takes before a run.
	for _, seed := range []uint64{1, 7, 11, 42, 49, 51} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			w := famtest.New(t, catalog)
			k := &walk{t: t, w: w, h: connect(t, w), r: rand.New(rand.NewPCG(seed, 7)), seed: seed, off: map[string]bool{}}
			w.Advance(12345 * time.Millisecond)
			k.sensors()
			k.settings()
			for _, name := range washers {
				famtest.Do[energy.Record](w, "adam", "energy_appliance_create", args{"name": name, "profile": k.profile()})
			}
			for range 45 {
				k.step()
				k.invariants()
			}
			accepted += k.accepted
		})
	}
	// A walk that confirms nothing checks nothing.
	if !t.Failed() && accepted < 15 {
		t.Fatal("only accepted", accepted)
	}
}
