package assets_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
	"familyhub/internal/recur"
	"familyhub/internal/todo"
)

// Random sequences of what a family does with the maintenance of one car: a
// plan by date, one by kilometres, one by hours and a seasonal one. After every
// step the rules of the module still hold. A failure names its seed and steps.
func TestRandomServiceSteps(t *testing.T) {
	for _, seed := range []uint64{15, 42, 59} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); randomService(t, seed) })
	}
}

var works = []string{"výměna oleje", "rozvody", "filtr kompresoru", "přezutí"}

func randomService(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 7))
	w := famtest.New(t, catalog)
	w.Advance(12345 * time.Millisecond)
	blue, _ := cars(w)
	var steps []string
	try := func(name string, in args) {
		t.Helper()
		_, err := famtest.Try[any](w, "adam", name, in)
		steps = append(steps, fmt.Sprintf("%s %v -> %v", name, in, err))
		if err != nil && domain.AsError(err).Code == domain.ErrInternal.Code {
			t.Fatalf("seed %d, internal error:\n%s", seed, strings.Join(steps, "\n"))
		}
	}
	km, hours := 50000, 300
	try("asset_reading_add", args{"asset": blue.ID, "value": km})
	try("asset_reading_add", args{"asset": blue.ID, "metric": "hours", "value": hours})
	plans := []string{
		plan(w, args{"asset": blue.ID, "work": works[0], "next_date": "2027-01-05", "every_months": 1}).ID,
		plan(w, args{"asset": blue.ID, "work": works[1], "next_km": 52000, "every_km": 3000, "lead_km": 200}).ID,
		plan(w, args{"asset": blue.ID, "work": works[2], "every_hours": 50, "last_done": "2026-12-01", "every_months": 6}).ID,
		plan(w, args{"asset": blue.ID, "work": works[3], "fixed_dates": []string{"04-01", "11-01"}, "lead_days": 20}).ID,
	}
	day := func(offset int) string { return w.Clock().AddDate(0, 0, offset).Format(time.DateOnly) }
	// A counter mostly grows; sometimes it is read lower, or it was replaced.
	reading := func(now *int, by int) int {
		switch r.IntN(8) {
		case 0:
			return max(0, *now-r.IntN(by))
		case 1:
			*now = r.IntN(by)
		default:
			*now += r.IntN(by)
		}
		return *now
	}
	var last func()
	tasksOn := true
	for step := range 30 {
		var tasks []string
		w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(todo_id::text ORDER BY o.created_at, m.work, todo_id), '{}') FROM maintenance_tasks m JOIN objects o ON o.id=m.todo_id`).Scan(&tasks))
		task := ""
		if len(tasks) > 0 {
			task = tasks[r.IntN(len(tasks))]
		}
		var open []string // tasks of any kind, also somebody's own
		w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(array_agg(t.object_id::text ORDER BY o.created_at, o.title, o.id), '{}') FROM todos t
			JOIN objects o ON o.id=t.object_id WHERE t.status='open'`).Scan(&open))
		logs := famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items
		slices.SortStableFunc(logs, func(a, b assets.Log) int { return strings.Compare(a.Work+a.DoneOn.String(), b.Work+b.DoneOn.String()) })
		id := plans[r.IntN(len(plans))]
		var act func()
		switch r.IntN(20) {
		case 0, 12:
			act = func() { try("todo_complete", args{"id": task}) }
		case 1:
			act = func() { try("todo_skip", args{"id": task}) }
		case 2:
			act = func() { try("todo_cancel", args{"id": task}) }
		case 3:
			act = func() { try("todo_reopen", args{"id": task}) }
		case 4:
			in := args{"id": id}
			switch r.IntN(9) {
			case 8:
				// The same dates in another order, or one more of them.
				now := slices.Clone(getPlan(w, id).Rule.FixedDates)
				r.Shuffle(len(now), func(i, j int) { now[i], now[j] = now[j], now[i] })
				if r.IntN(2) == 0 {
					now = append(now, []string{"01-20", "05-01", "07-10", "12-01"}[r.IntN(4)])
				}
				slices.Sort(now)
				now = slices.Compact(now)
				r.Shuffle(len(now), func(i, j int) { now[i], now[j] = now[j], now[i] })
				in["fixed_dates"] = now
			case 0:
				in["every_months"] = 1 + r.IntN(8)
			case 1:
				in["next_date"] = day(1 + r.IntN(90))
			case 2:
				in["lead_days"] = r.IntN(40)
			case 3:
				in["active"] = r.IntN(3) > 0
			case 4:
				in["every_km"] = 1000 * (1 + r.IntN(5))
			case 5:
				in["next_km"] = km + r.IntN(3000)
			case 6:
				in["every_hours"] = 20 * (1 + r.IntN(5))
			case 7:
				in["fixed_dates"] = [][]string{{"04-01", "11-01"}, {"04-15", "11-15"}, {"03-01"}}[r.IntN(3)]
			}
			act = func() {
				before := getPlan(w, id)
				try("maintenance_plan_update", in)
				dates, ok := in["fixed_dates"].([]string)
				old := before.State.DueOn
				if !ok || old == nil || !slices.Contains(dates, fmt.Sprintf("%02d-%02d", int(old.Month), old.Day)) ||
					before.State.MetOn != nil && !old.After(*before.State.MetOn) {
					return
				}
				if now := getPlan(w, id).State.DueOn; now == nil || now.After(*old) {
					t.Fatalf("seed %d: the waiting term %s became %v\n%s", seed, old, now, strings.Join(steps, "\n"))
				}
			}
		case 5:
			if len(logs) == 0 {
				continue
			}
			old := logs[r.IntN(len(logs))]
			in := args{"id": old.ID}
			switch r.IntN(7) {
			case 0, 1:
				in["done_on"] = day(-r.IntN(60))
			case 2:
				in["amount"], in["currency"], in["note"] = 100+r.IntN(900), "CZK", "účtenka"
			case 3:
				in["odometer"] = max(0, km-r.IntN(5000))
			case 4:
				in["hours"] = max(0, hours-r.IntN(100))
			case 5:
				in["work"] = works[r.IntN(len(works))]
			case 6:
				in["part"] = []string{"filtr kompresoru", "svíčky"}[r.IntN(2)]
			}
			act = func() {
				correct(t, w, blue.ID, plans, in, try, func() string { return fmt.Sprintf("seed %d\n%s", seed, strings.Join(steps, "\n")) })
			}
		case 16:
			if len(logs) == 0 || task == "" {
				continue
			}
			in := args{"id": logs[r.IntN(len(logs))].ID, "todo_id": task}
			if r.IntN(3) == 0 && len(open) > 0 {
				in["todo_id"] = open[r.IntN(len(open))]
			}
			act = func() { try("service_log_update", in) }
		case 19:
			// The task itself is put on another day, or loses its day.
			in := args{"id": task, "due": []string{day(r.IntN(40)), day(1 + r.IntN(40)), ""}[r.IntN(3)]}
			act = func() {
				var v int
				_ = w.Pool.QueryRow(ctx, `SELECT version FROM objects WHERE id=nullif($1,'')::uuid`, task).Scan(&v)
				in["version"] = v
				try("todo_update", in)
			}
		case 17:
			act = func() { try("todo_create", args{"title": "umýt auto", "about": blue.ID}) }
		case 6:
			on := r.IntN(3) > 0
			act = func() {
				steps = append(steps, fmt.Sprint("module todo ", on))
				w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, on))
				tasksOn = on
			}
		case 7:
			d := time.Duration(1+r.IntN(60*24*40))*time.Minute + time.Duration(r.IntN(60000))*time.Millisecond
			act = func() { steps = append(steps, fmt.Sprint("outage or wait ", d)); w.Advance(d) }
		case 8:
			if last == nil {
				continue
			}
			act = last
		case 9:
			in := args{"asset": blue.ID, "value": reading(&km, 3000)}
			if r.IntN(2) == 0 {
				in = args{"asset": blue.ID, "metric": "hours", "value": reading(&hours, 80)}
			}
			if r.IntN(4) == 0 {
				in["date"] = day(-r.IntN(60))
			}
			act = func() { try("asset_reading_add", in) }
		case 10, 13:
			in := args{"asset": blue.ID, "work": works[r.IntN(len(works))], "done_on": day(-[]int{0, 0, r.IntN(90)}[r.IntN(3)])}
			if r.IntN(2) == 0 {
				in["odometer"] = km
			}
			if r.IntN(2) == 0 {
				in["hours"] = hours
			}
			act = func() { try("service_log_create", in) }
		default:
			act = func() {
				steps = append(steps, "tick")
				w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			}
		}
		act()
		last = act
		if bad := views(w, plans); bad != "" {
			t.Fatalf("seed %d, step %d: %s\n%s", seed, step, bad, strings.Join(steps, "\n"))
		}
		for i, plan := range plans {
			if bad := broken(w, plan, tasksOn); bad != "" {
				t.Fatalf("seed %d, step %d, plan %s: %s\n%s", seed, step, works[i], bad, strings.Join(steps, "\n"))
			}
		}
	}
}

// correct changes a record and holds what a correction may not do: move a
// counter it did not touch, or leave a plan counting from another work.
func correct(t *testing.T, w *famtest.World, asset string, plans []string, in args, try func(string, args), where func() string) {
	t.Helper()
	counters := func() (out string) {
		w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(metric||' '||value, ', ' ORDER BY metric), '') FROM
			(SELECT DISTINCT ON (metric) metric, value FROM asset_readings WHERE asset_id=$1 ORDER BY metric, measured_at DESC, id DESC) x`, asset).Scan(&out))
		return out
	}
	find := func() (assets.Log, bool) {
		for _, l := range famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items {
			if l.ID == in["id"] {
				return l, true
			}
		}
		return assets.Log{}, false
	}
	before, was := counters(), map[string]assets.Plan{}
	for _, id := range plans {
		was[id] = getPlan(w, id)
	}
	old, _ := find()
	try("service_log_update", in)
	l, ok := find()
	if !ok || l.Version == old.Version {
		return
	}
	if l.DoneOn == old.DoneOn && in["odometer"] == nil && in["hours"] == nil {
		if now := counters(); now != before {
			t.Fatalf("counters %q became %q: %s", before, now, where())
		}
	}
	if l.DoneOn == old.DoneOn && l.Work == old.Work && l.Part == old.Part {
		return
	}
	for _, id := range plans {
		p := getPlan(w, id)
		// Every work of this car is named after its plan.
		matches := l.Work == p.Work || l.Part == p.Work
		switch {
		case p.State.BaseLog == l.ID && !matches && !bound(w, l.ID) && (old.Work == p.Work || old.Part == p.Work):
			t.Fatalf("%s counts from a record of %q: %s", p.Work, l.Work, where())
		case !matches || old.Work == l.Work && old.Part == l.Part && old.DoneOn == l.DoneOn:
		// A record long before a yearly term does not move such a plan.
		case len(p.Rule.FixedDates) > 0:
		// Named by hand, or left to the task that waits.
		case was[id].State.BaseLog == "" && was[id].State.BaseOn != nil, was[id].TodoID != "" && was[id].State.BaseLog != l.ID:
		case was[id].State.BaseLog != l.ID && old.DoneOn == l.DoneOn && (old.Work == p.Work || old.Part == p.Work):
		case p.State.BaseOn == nil || p.State.BaseOn.Before(l.DoneOn):
			t.Fatalf("%s counts from %v, the last performance was %s: %s", p.Work, p.State.BaseOn, l.DoneOn, where())
		}
	}
}

// bound: somebody or a task put the record behind a task, whoever may see it.
func bound(w *famtest.World, logID string) bool {
	return count(w, `SELECT count(*) FROM service_logs WHERE object_id=$1 AND todo_id IS NOT NULL`, logID) > 0
}

// views: the plan, what is due and the agenda name the same day.
func views(w *famtest.World, plans []string) string {
	w.T.Helper()
	today := recur.DateOf(w.Clock(), famtest.Prague)
	due := famtest.Do[assets.Due](w, "adam", "asset_due", args{"days": 30})
	agendaDays := map[string]string{}
	for _, it := range famtest.Do[agenda.Day](w, "adam", "agenda_get", args{"days": 31}).Notices {
		agendaDays[it.Title] = it.Date.String()
	}
	for _, id := range plans {
		p := getPlan(w, id)
		if !p.Active {
			continue
		}
		// The first condition reached; how long ahead the task comes is not it.
		want := ""
		if d := p.State.DueOn; d != nil {
			want = d.String()
		}
		for _, m := range []struct {
			at   *float64
			lead int
			unit string
		}{{p.State.DueKm, p.Rule.LeadKm, "km"}, {p.State.DueHours, p.Rule.LeadHours, "hours"}} {
			var now *float64
			w.Must(w.Pool.QueryRow(ctx, `SELECT (SELECT value::float8 FROM asset_readings WHERE asset_id=$1 AND metric=$2
				ORDER BY measured_at DESC, id DESC LIMIT 1)`, p.AssetID, m.unit).Scan(&now))
			if m.at != nil && now != nil && *now >= *m.at-float64(m.lead) && (want == "" || want > today.String()) {
				want = today.String()
			}
		}
		if p.Due != want {
			return fmt.Sprintf("%s is due %q, want %q", p.Work, p.Due, want)
		}
		listed := slices.ContainsFunc(due.Services, func(x assets.Plan) bool { return x.ID == id })
		if within := want != "" && want <= today.AddDays(30).String(); listed != within {
			return fmt.Sprintf("%s due %q listed in 30 days: %v", p.Work, want, listed)
		}
		title := p.Work + " – " + p.Asset
		got, shown := agendaDays[title]
		if apart, ok := agendaDays[title+" (termín údržby)"]; ok {
			got, shown = apart, true
		}
		if shown && got != want {
			return fmt.Sprintf("agenda says %s for %s, the plan %q", got, p.Work, want)
		}
		if shown || want == "" || want > today.AddDays(30).String() {
			continue
		}
		// Only a task of the same term may stand for it.
		if n := count(w, `SELECT count(*) FROM todos t LEFT JOIN maintenance_tasks m ON m.todo_id=t.object_id
			WHERE t.object_id=nullif($1,'')::uuid AND t.status='open'
			AND (t.due_date=$2::text::date OR t.due_date=m.day AND t.due_date<=$3::text::date AND $2::text::date<=$3::text::date)`,
			p.TodoID, want, today.String()); n == 0 {
			return fmt.Sprintf("%s due %s is missing in the agenda", p.Work, want)
		}
	}
	return ""
}

// broken names the rule of the module that no longer holds.
func broken(w *famtest.World, planID string, tasksOn bool) string {
	w.T.Helper()
	if n := count(w, `SELECT count(*) FROM service_logs l JOIN objects o ON o.id=l.object_id JOIN todos t ON t.object_id=l.todo_id
		WHERE o.deleted_at IS NULL AND l.auto AND t.status<>'done'`); n != 0 {
		return "the log holds work that was not done"
	}
	p := getPlan(w, planID)
	logs := famtest.Do[assets.Logs](w, "adam", "service_log_list", nil).Items
	same := func(a, b *float64) bool { return a == b || a != nil && b != nil && *a == *b }
	if i := slices.IndexFunc(logs, func(l assets.Log) bool { return l.ID == p.State.BaseLog }); i >= 0 {
		l := logs[i]
		// A record somebody bound to a task may name anything.
		if !bound(w, l.ID) && l.Work != p.Work && l.Part != p.Work {
			return fmt.Sprintf("counted from a record of %q, part %q", l.Work, l.Part)
		}
		if p.State.BaseOn == nil || *p.State.BaseOn != l.DoneOn || !same(p.State.BaseKm, l.Odometer) || !same(p.State.BaseHours, l.Hours) {
			return fmt.Sprintf("counted from %v %v %v, the record says %s %v %v", p.State.BaseOn, num(p.State.BaseKm), num(p.State.BaseHours),
				l.DoneOn, num(l.Odometer), num(l.Hours))
		}
	}
	// The next term: the one named, else the last work and the interval.
	want := ""
	switch {
	case p.Rule.NextDate != "" && !p.State.SpentDate:
		want = p.Rule.NextDate
	case p.State.BaseOn != nil && p.Rule.EveryMonths > 0 && len(p.Rule.FixedDates) == 0:
		want = recur.Interval{Months: p.Rule.EveryMonths}.Next(*p.State.BaseOn).String()
	}
	if want != "" && (p.State.DueOn == nil || p.State.DueOn.String() != want) {
		return fmt.Sprintf("next term %v, want %s (rule %+v, base %v)", p.State.DueOn, want, p.Rule, p.State.BaseOn)
	}
	for _, m := range []struct {
		name        string
		due, base   *float64
		next, every int
		spent       bool
	}{{"km", p.State.DueKm, p.State.BaseKm, p.Rule.NextKm, p.Rule.EveryKm, p.State.SpentKm},
		{"hours", p.State.DueHours, p.State.BaseHours, p.Rule.NextHours, p.Rule.EveryHours, p.State.SpentHours}} {
		var term *float64
		switch {
		case m.next > 0 && !m.spent:
			v := float64(m.next)
			term = &v
		case m.base != nil && m.every > 0:
			v := *m.base + float64(m.every)
			term = &v
		}
		if !same(m.due, term) {
			return fmt.Sprintf("next %s %v, want %v (rule %+v, base %v)", m.name, num(m.due), num(term), p.Rule, num(m.base))
		}
	}
	if len(p.Rule.FixedDates) > 0 && p.State.DueOn != nil && (p.Rule.NextDate == "" || p.State.SpentDate) {
		d := *p.State.DueOn
		if !slices.Contains(p.Rule.FixedDates, fmt.Sprintf("%02d-%02d", int(d.Month), d.Day)) {
			return fmt.Sprintf("term %s is none of %v", d, p.Rule.FixedDates)
		}
		if p.State.BaseOn != nil && !d.After(*p.State.BaseOn) {
			return fmt.Sprintf("term %s is not after the last work %s", d, p.State.BaseOn)
		}
	}
	if !tasksOn {
		return ""
	}
	if n := count(w, `SELECT count(*) FROM (SELECT l.from_id FROM object_links l JOIN service_logs s ON s.object_id=l.from_id
		JOIN objects o ON o.id=l.to_id WHERE o.kind='todo' AND o.deleted_at IS NULL GROUP BY l.from_id HAVING count(*)>1) x`); n != 0 {
		return "one performance belongs to two tasks"
	}
	// One open task of the work of the plan, on the day the plan says.
	var open []todo.Todo
	for _, t := range todos(w) {
		if t.Status == todo.Open && strings.HasPrefix(t.Title, p.Work+" – ") {
			open = append(open, t)
		}
	}
	if len(open) > 1 {
		return fmt.Sprintf("%d open tasks", len(open))
	}
	// A day somebody chose stays theirs.
	if p.TodoID != "" && len(open) == 1 && open[0].ID == p.TodoID && p.Active && p.State.DueOn != nil && open[0].DueDate != nil &&
		count(w, `SELECT count(*) FROM todos t JOIN maintenance_tasks m ON m.todo_id=t.object_id WHERE t.object_id=$1 AND t.due_date=m.day`, p.TodoID) == 1 {
		today := w.Clock().In(famtest.Prague).Format(time.DateOnly)
		due, term := open[0].DueDate.String(), p.State.DueOn.String()
		reached := p.Condition == "due" && term > today && due <= today
		if !reached && (term > today && due != term || term <= today && due > today) {
			return fmt.Sprintf("task due %s, term %s, today %s", due, term, today)
		}
	}
	return ""
}

func num(v *float64) any {
	if v == nil {
		return "-"
	}
	return *v
}
