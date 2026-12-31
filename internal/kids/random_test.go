package kids_test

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
)

type job struct {
	id, status, due, chore string
	children               []string // whose chore it is
}

type walk struct {
	t     *testing.T
	w     *famtest.World
	r     *rand.Rand
	seed  uint64
	now   time.Time
	steps []string
	last  func()
	ok    int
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

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// do runs an operation; only a refusal the rules know is let through.
func (k *walk) do(who, op string, a args) bool {
	k.t.Helper()
	k.note("%s %s %v", who, op, a)
	a["request_id"] = fmt.Sprintf("s%d-%d", k.seed, len(k.steps))
	out, err := famtest.Try[json.RawMessage](k.w, who, op, a)
	if err != nil {
		for _, ok := range []*domain.Error{domain.ErrStateConflict, domain.ErrInvalid, domain.ErrNotFound, domain.ErrForbidden, domain.ErrVersionConflict} {
			if errors.Is(err, ok) {
				k.note("  refused: %v", err)
				return false
			}
		}
		k.fail("%s: %v", op, err)
	}
	k.ok++
	k.last = func() {
		before := k.snapshot()
		again, err := famtest.Try[json.RawMessage](k.w, who, op, a)
		if err != nil || !sameJSON(again, out) || k.snapshot() != before {
			k.fail("repeated %s wrote again: %v", op, err)
		}
	}
	return true
}

func query[T any](k *walk, scan func(func(...any) error) (T, error), sql string, a ...any) (out []T) {
	rows, err := k.w.Pool.Query(context.Background(), sql, a...)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		v, err := scan(rows.Scan)
		k.w.Must(err)
		out = append(out, v)
	}
	k.w.Must(rows.Err())
	return out
}

func (k *walk) jobs() []job {
	return query(k, func(scan func(...any) error) (j job, err error) {
		return j, scan(&j.id, &j.status, &j.due, &j.chore, &j.children)
	}, `SELECT t.object_id::text, t.status, coalesce(t.due_date::text,''), k.object_id::text, k.children::text[]
		FROM todos t JOIN objects o ON o.id=t.object_id AND o.deleted_at IS NULL
		JOIN object_links l ON l.from_id=t.object_id AND l.relation='about' JOIN kids_chores k ON k.object_id=l.to_id
		JOIN objects ko ON ko.id=k.object_id ORDER BY t.due_date, ko.title, ko.created_at, t.occurrence, o.created_at`)
}

func (k *walk) points() []string {
	return query(k, func(scan func(...any) error) (s string, err error) { return s, scan(&s) },
		`SELECT child_id::text||' '||kind||' '||delta||' '||coalesce(todo_id::text,'')||' '||coalesce(round,0) FROM kids_points ORDER BY id`)
}

// of is everything that belongs to one child: its points and its tasks.
func (k *walk) of(child string) string {
	var out []string
	for _, p := range k.points() {
		if strings.HasPrefix(p, child) {
			out = append(out, p)
		}
	}
	for _, j := range k.jobs() {
		if slices.Contains(j.children, child) {
			out = append(out, j.id+" "+j.status)
		}
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

func (k *walk) snapshot() string {
	return fmt.Sprint(k.points(), k.jobs(), query(k, func(scan func(...any) error) (s string, err error) { return s, scan(&s) },
		`SELECT todo_id::text||' '||state||' '||round FROM kids_completions ORDER BY todo_id`))
}

// check holds the rules of points after a step.
func (k *walk) check() {
	k.t.Helper()
	// The balance a parent sees is the sum of the entries.
	for _, b := range board(k.w, "adam").Children {
		var sum int
		var who string
		k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT id::text FROM principals WHERE display_name=$1 OR name=$1`, b.Name).Scan(&who))
		k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT coalesce(sum(delta),0)::int FROM kids_points WHERE child_id=$1`,
			who).Scan(&sum))
		if b.Balance == nil || *b.Balance != sum {
			k.fail("%s: balance %d, entries %d", b.Name, *b.Balance, sum)
		}
	}
	// What a completion says and what was credited for it agree: one credit for
	// one completion, none for a refused, waiting or taken back one.
	type credit struct {
		todo, child, state, status string
		round, points, net, rounds int
		shared                     bool
	}
	for _, x := range query(k, func(scan func(...any) error) (x credit, err error) {
		return x, scan(&x.todo, &x.child, &x.state, &x.status, &x.round, &x.points, &x.net, &x.rounds, &x.shared)
	}, `SELECT x.todo_id::text, ch::text, x.state, t.status, x.round, x.points,
		coalesce((SELECT sum(delta) FROM kids_points p WHERE p.todo_id=x.todo_id AND p.child_id=ch),0)::int,
		(SELECT count(*) FROM (SELECT p.round FROM kids_points p WHERE p.todo_id=x.todo_id AND p.child_id=ch
			GROUP BY p.round HAVING sum(p.delta)<>0) r)::int, t.status='done'
		FROM kids_completions x JOIN todos t ON t.object_id=x.todo_id, unnest(x.children) ch ORDER BY 1,2`) {
		want := 0
		if x.state == "approved" {
			want = x.points
		}
		if x.net != want || x.rounds > 1 {
			k.fail("task %s: completion %s for %d points, credited %d in %d rounds", x.todo, x.state, x.points, x.net, x.rounds)
		}
		if (x.state == "approved" || x.state == "pending") && x.status != "done" {
			k.fail("task %s is %s, its completion %s", x.todo, x.status, x.state)
		}
	}
	// No credit without a completion, and a done task of a chore has one.
	var stray int
	k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM kids_points p WHERE p.todo_id IS NOT NULL AND NOT EXISTS
		(SELECT 1 FROM kids_completions x WHERE x.todo_id=p.todo_id AND p.child_id=ANY(x.children))`).Scan(&stray))
	if stray != 0 {
		k.fail("%d credits without a completion", stray)
	}
	k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM todos t JOIN object_links l ON l.from_id=t.object_id
		AND l.relation='about' JOIN kids_chores c ON c.object_id=l.to_id
		WHERE t.status='done' AND NOT EXISTS (SELECT 1 FROM kids_completions x WHERE x.todo_id=t.object_id AND x.state<>'withdrawn')`).Scan(&stray))
	if stray != 0 {
		k.fail("%d done chores without a completion", stray)
	}
}

func (k *walk) pick(list ...string) string { return list[k.r.IntN(len(list))] }

func (k *walk) job() (job, bool) {
	soon := k.now.In(famtest.Prague).AddDate(0, 0, 1).Format("2006-01-02")
	jobs := slices.DeleteFunc(k.jobs(), func(j job) bool { return j.due > soon })
	if len(jobs) == 0 {
		return job{}, false
	}
	j := jobs[k.r.IntN(len(jobs))]
	return j, true
}

// onTask changes one chore task; the other child must not feel a task of one.
func (k *walk) onTask() {
	j, ok := k.job()
	if !ok {
		return
	}
	var others []string
	for _, name := range []string{"dite", "eva"} {
		if id := k.w.IDs[name].Principal.ID; !slices.Contains(j.children, id) {
			others = append(others, id)
		}
	}
	var before []string
	for _, id := range others {
		before = append(before, k.of(id))
	}
	who := k.pick("dite", "eva", "adam", "bara", "panel")
	switch op := k.pick("kids_done", "kids_done", "kids_done", "kids_undo", "kids_approve", "kids_approve", "todo_complete",
		"todo_skip", "todo_reopen", "todo_cancel", "todo_update"); op {
	case "kids_approve":
		// as the board lists them; it cannot be read while the module is off
		type wait struct {
			id    string
			round int
		}
		waiting := query(k, func(scan func(...any) error) (x wait, err error) { return x, scan(&x.id, &x.round) },
			`SELECT x.todo_id::text, x.round FROM kids_completions x JOIN todos t ON t.object_id=x.todo_id
			WHERE x.state='pending' ORDER BY x.done_at, t.due_date, x.points`)
		id, round := j.id, 1+k.r.IntN(2)
		if len(waiting) > 0 && k.r.IntN(4) > 0 {
			x := waiting[k.r.IntN(len(waiting))]
			id, round, others, before = x.id, x.round, nil, nil
		}
		k.do(k.pick("adam", "bara"), op, args{"id": id, "approve": k.r.IntN(2) == 0, "round": round})
	case "todo_update":
		var version int
		k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT version FROM objects WHERE id=$1`, j.id).Scan(&version))
		a := args{"id": j.id, "version": version}
		switch k.r.IntN(4) {
		case 0: // the task given to somebody else, or done by each on their own
			a["assignees"] = [][]string{{"dite"}, {"eva"}, {"dite", "eva"}, {}}[k.r.IntN(4)]
			a["everyone"] = k.r.IntN(2) == 0
			others, before = nil, nil
		case 1:
			a["scope"], a["repeat"] = k.pick("all", "future"), args{"freq": "daily", "interval": 1 + k.r.IntN(3)}
		default:
			a["due"] = k.now.In(famtest.Prague).AddDate(0, 0, k.r.IntN(2)).Format("2006-01-02") + "T23:59"
		}
		k.do("adam", op, a)
	case "todo_cancel":
		a := args{"id": j.id}
		if k.r.IntN(3) == 0 {
			a["scope"] = k.pick("all", "future")
		}
		k.do(who, op, a)
	case "todo_complete":
		a := args{"id": j.id}
		if k.r.IntN(4) == 0 {
			a["done_on"] = k.now.In(famtest.Prague).AddDate(0, 0, -1).Format("2006-01-02")
		}
		k.do(who, op, a)
	default:
		k.do(who, op, args{"id": j.id})
	}
	for i, id := range others {
		if k.of(id) != before[i] {
			k.fail("a task of one child changed the other's")
		}
	}
}

func (k *walk) chore() {
	children := [][]string{{"dite"}, {"eva"}, {"dite", "eva"}}[k.r.IntN(3)]
	a := args{"title": k.pick("Hračky", "Zuby", "Stůl"), "icon": "toys", "children": children, "points": 1 + k.r.IntN(5),
		"due":      k.now.In(famtest.Prague).AddDate(0, 0, k.r.IntN(2)).Format("2006-01-02"),
		"approval": k.r.IntN(2) == 0, "together": k.r.IntN(2) == 0}
	switch k.r.IntN(4) {
	case 0:
		a["repeat"] = args{"freq": "weekly"}
	case 1:
		a["repeat"] = args{"freq": "after_done", "after_days": 1}
	}
	k.do("adam", "kids_chore_create", a)
}

func (k *walk) choreUpdate() {
	ids := query(k, func(scan func(...any) error) (s string, err error) { return s, scan(&s) },
		`SELECT k.object_id::text FROM kids_chores k JOIN objects o ON o.id=k.object_id ORDER BY o.created_at, o.title`)
	if len(ids) == 0 {
		return
	}
	id := ids[k.r.IntN(len(ids))]
	var version int
	k.w.Must(k.w.Pool.QueryRow(context.Background(), `SELECT version FROM objects WHERE id=$1`, id).Scan(&version))
	a := args{"id": id, "version": version}
	switch k.r.IntN(4) {
	case 0:
		a["points"] = k.r.IntN(6)
	case 1:
		a["approval"] = k.r.IntN(2) == 0
	case 2:
		a["title"] = k.pick("Hračky", "Zuby", "Boty")
	case 3:
		a["active"] = false
	}
	k.do("adam", "kids_chore_update", a)
}

// reward asks for a reward, decides about one asked for, or adjusts points.
func (k *walk) reward() {
	ids := query(k, func(scan func(...any) error) (s string, err error) { return s, scan(&s) },
		`SELECT r.object_id::text FROM kids_rewards r JOIN objects o ON o.id=r.object_id ORDER BY o.created_at, o.title`)
	pending := query(k, func(scan func(...any) error) (s string, err error) { return s, scan(&s) },
		`SELECT id::text FROM kids_requests WHERE state='pending' ORDER BY asked_at, price`)
	switch n := k.r.IntN(4); {
	case n == 0 && len(ids) > 0:
		k.do(k.pick("dite", "eva"), "kids_reward_request", args{"id": ids[k.r.IntN(len(ids))]})
	case n == 1 && len(pending) > 0:
		k.do("adam", "kids_reward_decide", args{"id": pending[k.r.IntN(len(pending))], "approve": k.r.IntN(2) == 0})
	case n == 2:
		child := k.pick("dite", "eva")
		other := k.w.IDs[map[string]string{"dite": "eva", "eva": "dite"}[child]].Principal.ID
		before := k.of(other)
		k.do("adam", "kids_points_adjust", args{"child": child, "delta": k.r.IntN(11) - 5, "reason": "zkouška"})
		if k.of(other) != before {
			k.fail("points of one child changed the other's")
		}
	default:
		k.do("adam", "kids_reward_save", args{"title": "Zmrzlina", "icon": "icecream", "price": 1 + k.r.IntN(8)})
	}
}

func (k *walk) step() {
	k.pass(time.Duration(k.r.IntN(3*3600*1000)) * time.Millisecond)
	ctx := context.Background()
	switch n := k.r.IntN(20); {
	case n < 10:
		k.onTask()
	case n < 12:
		k.chore()
	case n < 14:
		k.choreUpdate()
	case n < 16:
		k.reward()
	case n < 17: // a module is off for a while, then on again
		module := k.pick(domain.ModKids, domain.ModTodo)
		k.note("module %s off", module)
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], module, false))
		k.onTask()
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], module, true))
		k.note("module %s on", module)
	case n < 19: // the Hub was down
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

// Whatever order people do things in, the points are the sum of what was done
// and approved, each completion once, and siblings do not touch each other.
func TestAnyOrderKeepsPointsTrue(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 4, 5, 6, 7, 8} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := world(t)
			w.SetClock("2026-12-30 06:00")
			w.Publish("panel", domain.ModKids)
			k := &walk{t: t, w: w, r: rand.New(rand.NewPCG(seed, 14)), seed: seed, now: famtest.Local(t, "2026-12-30 06:00")}
			k.pass(12345 * time.Millisecond)
			k.chore()
			k.chore()
			for range 60 {
				k.step()
				k.check()
			}
			if k.ok < 15 {
				k.fail("only %d changes went through", k.ok)
			}
		})
	}
}
