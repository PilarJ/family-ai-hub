package todo_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/todo"
)

// Random sequences over who does a repeated task of two people. After every
// step: nothing waits that everybody on it has done, and a change of what a
// series says hands no occurrence to somebody else. A member may lose access
// and come back; within the hour nothing waits for somebody without it.
func TestRandomPeopleSteps(t *testing.T) {
	for _, seed := range []uint64{0, 5, 106, 114} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); randomPeople(t, seed) })
	}
}

func randomPeople(t *testing.T, seed uint64) {
	r := rand.New(rand.NewPCG(seed, 23))
	w := famtest.New(t, catalog)
	w.Advance(12345 * time.Millisecond)
	var steps []string
	try := func(name string, in args) error {
		t.Helper()
		_, err := famtest.Try[any](w, "adam", name, in)
		steps = append(steps, fmt.Sprintf("%s %v -> %v", name, in, err))
		if err != nil && domain.AsError(err).Code == domain.ErrInternal.Code {
			t.Fatalf("seed %d, internal error:\n%s", seed, strings.Join(steps, "\n"))
		}
		return err
	}
	people := func() []string {
		return [][]string{{"adam"}, {"bara"}, {"adam", "bara"}, {"bara", "adam"}}[r.IntN(4)]
	}
	day := func(offset int) string { return w.Clock().AddDate(0, 0, offset).Format(time.DateOnly) }
	create := args{"title": "Koš", "space": "family", "due": day(1), "assignees": []string{"adam", "bara"},
		"repeat": args{"freq": "daily", "count": 6}}
	if r.IntN(2) == 0 {
		create["repeat"] = args{"freq": "after_done", "after_days": 1 + r.IntN(3)}
	}
	create[[]string{"rotate", "everyone"}[r.IntN(2)]] = true
	try("todo_create", create)
	who := func() map[string]string {
		var list [][]string
		w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(jsonb_agg(jsonb_build_array(t.object_id,
			coalesce((SELECT string_agg(principal_id::text, ',' ORDER BY position) FROM todo_people WHERE todo_id=t.object_id), ''))), '[]')
			FROM todos t WHERE t.status='open'`).Scan(&list))
		out := map[string]string{}
		for _, l := range list {
			out[l[0]] = l[1]
		}
		return out
	}
	away := -1 // the way bara lost access
	for step := range 20 {
		list := famtest.Do[todo.List](w, "adam", "todo_list", args{"view": "all", "limit": 200}).Items
		if len(list) == 0 {
			return
		}
		slices.SortStableFunc(list, func(a, b todo.Todo) int { return strings.Compare(a.Status+term(a), b.Status+term(b)) })
		x := list[r.IntN(len(list))]
		if i := slices.IndexFunc(list, func(y todo.Todo) bool { return y.Status == todo.Open }); i >= 0 && r.IntN(3) > 0 {
			x = list[i]
		}
		in := args{"id": x.ID, "version": x.Version}
		scope := []string{"this", "future", "all"}[r.IntN(3)]
		looks, before := false, who()
		jobRan := false
		// What anybody could be holding of the series of the task looked at.
		versions := func() (out map[string]int) {
			w.Must(w.Pool.QueryRow(ctx, `SELECT coalesce(jsonb_object_agg(o.id, o.version), '{}') FROM todos t
				JOIN objects o ON o.id=t.object_id WHERE t.series_id::text=$1`, x.SeriesID).Scan(&out))
			return out
		}
		held, last := versions(), len(steps)
		switch r.IntN(11) {
		case 0, 1:
			// Some day lately, not drawn: the sequences stay as they were.
			done := args{"id": x.ID, "done_on": day(-(step % 3))}
			if r.IntN(2) == 0 {
				done["person"] = []string{"adam", "bara"}[r.IntN(2)]
			}
			try("todo_complete", done)
		case 2:
			try([]string{"todo_skip", "todo_reopen"}[r.IntN(2)], args{"id": x.ID})
		case 3, 4:
			// Only what the task says, in its time of day included.
			in["scope"] = scope
			in[[]string{"title", "note", "priority"}[r.IntN(3)]] = []string{"high", "low"}[r.IntN(2)]
			looks = try("todo_update", in) == nil
		case 5:
			in["scope"], in["assignees"] = scope, people()
			try("todo_update", in)
		case 6:
			in["scope"], in["everyone"] = scope, r.IntN(2) == 0
			if r.IntN(2) == 0 {
				delete(in, "everyone")
				in["rotate"] = r.IntN(2) == 0
			}
			try("todo_update", in)
		case 7:
			in["scope"], in["repeat"] = []string{"future", "all"}[r.IntN(2)], args{"freq": "daily", "count": 3 + r.IntN(5)}
			try("todo_update", in)
		case 8:
			if away < 0 {
				away = r.IntN(2) // only the family space has these tasks
				access(w, losses[away].lose, "bara", "family")
				steps = append(steps, "bara: "+losses[away].name)
			} else {
				access(w, losses[away].back, "bara", "family")
				away = -1
				steps = append(steps, "bara is back")
			}
			later1h(w)
			jobRan = true
		default:
			d := time.Duration(1+r.IntN(60*30)) * time.Minute
			steps = append(steps, fmt.Sprint("wait ", d))
			w.Advance(d)
			tick(w)
		}
		fail := func(format string, a ...any) {
			t.Helper()
			t.Fatalf("seed %d, step %d: %s\n%s", seed, step, fmt.Sprintf(format, a...), strings.Join(steps, "\n"))
		}
		if in["scope"] == "future" || in["scope"] == "all" {
			if len(steps) > last && strings.HasPrefix(steps[last], "todo_update") && strings.HasSuffix(steps[last], "-> <nil>") {
				for id, now := range versions() {
					if now == held[id] {
						fail("%s kept version %d over a change of its series", id, now)
					}
				}
			}
		}
		if n := count(w, `SELECT count(*) FROM todos t WHERE t.status='open' AND t.everyone
			AND EXISTS(SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id)
			AND NOT EXISTS(SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NULL)`); n != 0 {
			fail("%d tasks wait although everybody has done them", n)
		}
		if n := count(w, `SELECT count(*) FROM todos t WHERE t.status='done' AND t.everyone
			AND t.done_on IS DISTINCT FROM (SELECT max(p.done_on) FROM todo_people p WHERE p.todo_id=t.object_id)`); n != 0 {
			fail("%d tasks were not done on the latest day of their parts", n)
		}
		if jobRan && away >= 0 {
			if n := count(w, `SELECT count(*) FROM todos t WHERE t.status='open' AND t.everyone
				AND EXISTS(SELECT 1 FROM todo_people p WHERE p.todo_id=t.object_id AND p.done_at IS NOT NULL)
				AND NOT EXISTS(SELECT 1 FROM todo_people p JOIN principals pr ON pr.id=p.principal_id
					WHERE p.todo_id=t.object_id AND p.done_at IS NULL AND pr.name<>'bara')`); n != 0 {
				fail("%d tasks wait for somebody without access", n)
			}
		}
		if looks && away < 0 {
			for id, now := range who() {
				if had, ok := before[id]; ok && had != now {
					fail("%s went from %q to %q by a change of what it says", id, had, now)
				}
			}
		}
	}
}
