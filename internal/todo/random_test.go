package todo_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/notify"
)

// Random sequences of what a family does with one repeated task; after every
// step the rules of the module still hold. A failure names its seed and steps.
func TestRandomTaskSteps(t *testing.T) {
	for _, seed := range []uint64{0, 5, 12, 14, 185, 282} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { randomTasks(t, seed) })
	}
}

func randomTasks(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 11))
	w := famtest.New(t, catalog)
	w.Advance(12345 * time.Millisecond)
	var steps []string
	kept := "" // a waiting task whose day the new rule certainly has
	try := func(name string, in args) {
		t.Helper()
		var waits bool
		if rule, ok := in["repeat"].(args); name == "todo_update" && ok && rule["freq"] == "daily" && in["due"] == nil {
			_ = w.Pool.QueryRow(ctx, `SELECT status='open' FROM todos WHERE object_id=$1`, in["id"]).Scan(&waits)
		}
		_, err := famtest.Try[any](w, "adam", name, in)
		steps = append(steps, fmt.Sprintf("%s %v -> %v", name, in, err))
		if waits && err == nil {
			kept = in["id"].(string)
		}
		if err != nil && domain.AsError(err).Code == domain.ErrInternal.Code {
			t.Fatalf("seed %d, internal error:\n%s", seed, strings.Join(steps, "\n"))
		}
	}
	day := func(offset int) string { return w.Clock().AddDate(0, 0, offset).Format(time.DateOnly) }
	repeat := func() args {
		switch r.IntN(5) {
		case 0, 4:
			return args{"freq": "daily"}
		case 1:
			return args{"freq": "weekly"}
		case 2:
			return args{"freq": "after_done", "after_days": 1}
		}
		return args{"freq": "after_done", "after_days": 1 + r.IntN(20)}
	}
	// Half of the runs start as an interval, done before its day.
	first := repeat()
	if r.IntN(2) == 0 {
		first = args{"freq": "after_done", "after_days": 1}
	}
	create := args{"title": "Zalít", "due": day(1) + "T10:00", "remind_before": []int{60}, "repeat": first}
	try("todo_create", create)

	type row struct{ id, status, occurrence, done string }
	rows := func() (out []row) {
		t.Helper()
		var list [][]string
		w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(jsonb_agg(jsonb_build_array(t.object_id, t.status, coalesce(t.occurrence,''),
			concat_ws('|', o.title, t.due_date, t.due_at, t.done_on)) ORDER BY o.created_at, t.occurrence, t.object_id), '[]')
			FROM todos t JOIN objects o ON o.id=t.object_id`).Scan(&list))
		for _, l := range list {
			out = append(out, row{l[0], l[1], l[2], l[3]})
		}
		return out
	}
	done := map[string]string{}
	putOff := map[string]time.Time{}  // what adam put off and until when
	everOff := map[string]time.Time{} // the furthest it was ever put off
	var last func()
	on := true
	for step := range 25 {
		all := rows()
		pick := func() string {
			if len(all) == 0 {
				return ""
			}
			// Mostly one that waits.
			if r.IntN(4) > 0 {
				for _, x := range all {
					if x.status == "open" {
						return x.id
					}
				}
			}
			return all[r.IntN(len(all))].id
		}
		id := pick()
		version := func() int {
			var v int
			_ = w.Pool.QueryRow(ctx, `SELECT version FROM objects WHERE id=$1`, id).Scan(&v)
			return v
		}
		var act func()
		switch r.IntN(20) {
		case 0:
			act = func() { try("todo_complete", args{"id": id}) }
		case 1:
			act = func() { try("todo_skip", args{"id": id}) }
		case 2:
			act = func() { try("todo_cancel", args{"id": id}) }
		case 3:
			delete(done, id)
			act = func() { delete(done, id); try("todo_reopen", args{"id": id}) }
		case 4:
			in := args{"id": id, "version": version(), "due": day(r.IntN(5)) + "T23:30"}
			act = func() { try("todo_update", in) }
		case 5, 9, 10:
			in := args{"id": id, "version": version(), "scope": []string{"all", "future"}[r.IntN(2)]}
			switch r.IntN(5) {
			case 3:
				in["due"] = day(r.IntN(5)) // a task of a day: no reminder of its own
			case 4:
				in["remind_before"] = []int{}
			case 0:
				in["title"] = fmt.Sprint("Zalít ", step)
			case 1:
				in["due"] = day(r.IntN(5)) + "T23:45"
			case 2:
				in["repeat"] = repeat()
			}
			act = func() { try("todo_update", in) }
		case 14:
			// Done, and at once the rule of what comes next is changed: the
			// order in which an early completion matters.
			change := []string{"all", "future"}[r.IntN(2)]
			freq := []string{"daily", "daily", "weekly"}[r.IntN(3)]
			act = func() {
				try("todo_complete", args{"id": id})
				var next string
				var v int
				if err := w.Pool.QueryRow(ctx, `SELECT t.object_id, o.version FROM todos t JOIN objects o ON o.id=t.object_id
					WHERE t.status='open' ORDER BY t.due_date, t.occurrence LIMIT 1`).Scan(&next, &v); err != nil {
					return
				}
				try("todo_update", args{"id": next, "version": v, "scope": change, "repeat": args{"freq": freq}})
			}
		case 15, 16, 17:
			// Also to the very moment a term is moved to, or has been.
			until := day(r.IntN(3)) + []string{"T23:30", "T23:45", "T22:30", "T22:45", "T09:00"}[r.IntN(5)]
			if r.IntN(2) == 0 {
				var due time.Time
				if w.Pool.QueryRow(ctx, `SELECT due_at FROM todos WHERE object_id=$1 AND due_at IS NOT NULL`, id).Scan(&due) == nil {
					until = due.In(w.Clock().Location()).Add(-time.Duration(r.IntN(2)) * time.Hour).Format("2006-01-02T15:04")
				}
			}
			act = func() {
				_, err := famtest.Try[any](w, "adam", "todo_snooze", args{"id": id, "until": until})
				steps = append(steps, fmt.Sprintf("snooze %s until %s -> %v", id, until, err))
				if err == nil {
					putOff[id] = famtest.Local(t, strings.Replace(until, "T", " ", 1))
					if putOff[id].After(everOff[id]) {
						everOff[id] = putOff[id]
					}
				}
			}
		case 18, 19:
			// On to the very moment something was put off to, and told; half of
			// the time the term first moves so that its reminder falls there too.
			var next time.Time
			of := ""
			for id, until := range putOff {
				if next.IsZero() || until.Before(next) || until.Equal(next) && id < of {
					next, of = until, id
				}
			}
			if next.IsZero() {
				continue
			}
			move := r.IntN(2) == 0
			act = func() {
				if move {
					var v int
					_ = w.Pool.QueryRow(ctx, `SELECT version FROM objects WHERE id=$1`, of).Scan(&v)
					try("todo_update", args{"id": of, "version": v, "remind_before": []int{60},
						"due": next.Add(time.Hour).In(w.Clock().Location()).Format("2006-01-02T15:04")})
				}
				steps = append(steps, fmt.Sprint("wait till ", next))
				if d := next.Sub(w.Clock()); d > 0 {
					w.Advance(d + 12345*time.Millisecond)
				}
				w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			}
		case 6:
			enable := r.IntN(2) == 0
			act = func() {
				steps = append(steps, fmt.Sprint("module todo ", enable))
				w.Must(w.Runner.SetModule(ctx, w.IDs["adam"], domain.ModTodo, enable))
				on = enable
			}
		case 7:
			d := time.Duration(1+r.IntN(60*[]int{2, 24 * 5}[r.IntN(2)]))*time.Minute + time.Duration(r.IntN(60000))*time.Millisecond
			act = func() { steps = append(steps, fmt.Sprint("outage or wait ", d)); w.Advance(d) }
		case 8:
			if last == nil {
				continue
			}
			act = last
		default:
			act = func() {
				steps = append(steps, "tick")
				w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
			}
		}
		kept = ""
		act()
		last = act
		fail := func(format string, a ...any) {
			t.Helper()
			t.Fatalf("seed %d, step %d: %s\n%v\n%s", seed, step, fmt.Sprintf(format, a...), rows(), strings.Join(steps, "\n"))
		}
		now := rows()
		byID := map[string]row{}
		for _, x := range now {
			byID[x.id] = x
		}
		for id, was := range done {
			if x, ok := byID[id]; !ok || x.status != "done" || x.done != was {
				fail("done occurrence %s changed or gone: %+v, was %s", id, x, was)
			}
		}
		for _, x := range now {
			if x.status == "done" {
				done[x.id] = x.done
			}
		}
		if n := count(w, `SELECT count(*) FROM (SELECT t.series_id FROM todos t JOIN todo_series s ON s.object_id=t.series_id
			WHERE s.after_done IS NOT NULL AND t.status='open' GROUP BY 1 HAVING count(*)>1) x`); n != 0 {
			fail("an interval with more than one open occurrence")
		}
		if kept != "" && byID[kept].status != "open" {
			fail("the edit of the series took away the waiting task %s", kept)
		}
		var twice int
		w.Must(w.Pool.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM notices n JOIN deliveries d ON d.notice_id=n.id
			WHERE d.channel='hub' AND d.state='sent' GROUP BY n.object_id, n.principal_id, n.occurrence, n.at HAVING count(DISTINCT n.id)>1) x`).Scan(&twice))
		if twice != 0 {
			fail("told twice for one moment")
		}
		// What was put off waits while the task does; a change of it is no
		// answer to the reminder.
		for id, until := range putOff {
			if byID[id].status != "open" || !until.After(w.Clock()) {
				delete(putOff, id)
				continue
			}
			var waits bool
			w.Must(w.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE object_id=$1 AND principal_id=$2
				AND at=$3 AND state IN ('planned','sent','confirmed'))`, id, w.IDs["adam"].Principal.ID, until).Scan(&waits))
			if !waits {
				fail("what was put off until %s is gone: %s", until, id)
			}
		}
		if !on {
			continue
		}
		// Every reminder ahead is planned exactly once for its moment, unless it
		// had been put off to that moment or further.
		var missing int
		offID, offUntil := []string{}, []time.Time{}
		for id, until := range everOff {
			offID, offUntil = append(offID, id), append(offUntil, until)
		}
		w.Must(w.Pool.QueryRow(ctx, `WITH want AS (
				SELECT object_id, due_at - make_interval(mins => m) AS at FROM todos, unnest(remind_before) m WHERE status='open' AND due_at IS NOT NULL
				UNION SELECT object_id, a FROM todos, unnest(remind_at) a WHERE status='open')
			SELECT count(*) FROM want WHERE at>$1 AND (SELECT count(*) FROM notices n WHERE n.object_id=want.object_id AND n.at=want.at
				AND n.principal_id=$2 AND n.key<>'snooze' AND n.state IN ('planned','sent','confirmed'))<>1
				AND NOT EXISTS (SELECT 1 FROM unnest($3::uuid[], $4::timestamptz[]) AS z(id, until)
					WHERE z.id=want.object_id AND z.until>=want.at)`, w.Clock(), w.IDs["adam"].Principal.ID, offID, offUntil).Scan(&missing))
		if missing != 0 {
			fail("%d reminders not planned once", missing)
		}
	}
}

func count(w *famtest.World, q string) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, q).Scan(&n))
	return n
}
