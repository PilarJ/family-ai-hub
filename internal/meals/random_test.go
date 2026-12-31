package meals_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
)

// entry is one item of a list as stored.
type entry struct {
	ID, List, Key, Title, Unit, State string
	Quantity                          *float64
	Source                            string // the plan of the week, empty for what a person added
	Edited                            bool
	Batch                             int64
	Version                           int
}

func (e entry) amount() (string, float64) {
	family, factor := e.Unit, 1.0
	switch e.Unit {
	case "kg":
		family, factor = "g", 1000
	case "l":
		family, factor = "ml", 1000
	}
	if e.Quantity == nil {
		return "", 0
	}
	return family, *e.Quantity * factor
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
	// touched: a person did something to the list, so it may rightly ask for
	// less than the plan. stocked: something of the kitchen was confirmed.
	touched, stocked bool
	// unbought are items a person returned from the bought ones; restored are
	// those the export had taken back and a person returned: both stay theirs,
	// and a restored one counts for the plan. had are those bought at some
	// time: taken off the list afterwards and brought back, they are returned
	// from the bought ones too.
	unbought, restored, had map[string]bool
	// grown is when an item last asked for more.
	grown map[string]time.Time
}

func (k *walk) fail(format string, a ...any) {
	k.t.Helper()
	k.t.Fatalf("seed %d: %s\n%s", k.seed, fmt.Sprintf(format, a...), strings.Join(k.steps, "\n"))
}

func (k *walk) note(format string, a ...any) {
	k.steps = append(k.steps, k.now.Format("01-02 15:04:05.000 ")+fmt.Sprintf(format, a...))
}

func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

func (k *walk) snapshot() string {
	raw, err := json.Marshal(k.entries())
	k.w.Must(err)
	return string(raw)
}

// do runs an operation; only a refusal the rules know is let through.
func (k *walk) do(who, op string, a args) (json.RawMessage, bool) {
	k.t.Helper()
	k.note("%s %s %v", who, op, a)
	a["request_id"] = fmt.Sprintf("s%d-%d", k.seed, len(k.steps))
	out, err := famtest.Try[json.RawMessage](k.w, who, op, a)
	if err != nil {
		for _, ok := range []*domain.Error{domain.ErrStateConflict, domain.ErrForbidden, domain.ErrVersionConflict, domain.ErrNotFound} {
			if errors.Is(err, ok) {
				k.note("  refused: %v", err)
				return nil, false
			}
		}
		k.fail("%s: %v", op, err)
	}
	k.ok++
	k.last = func() {
		before := k.snapshot()
		again, err := famtest.Try[json.RawMessage](k.w, who, op, a)
		// An answer with a list that is gone from sight is not handed out again.
		if errors.Is(err, domain.ErrNotFound) {
			again, err = out, nil
		}
		if err != nil || !sameJSON(again, out) || k.snapshot() != before {
			k.fail("repeated %s wrote again: %v", op, err)
		}
	}
	return out, true
}

func (k *walk) entries() (out []entry) {
	rows, err := k.w.Pool.Query(k.t.Context(), `SELECT o.id::text, i.list_id::text, i.match_key, o.title, i.unit, i.state,
		i.quantity::float8, coalesce(i.source_id::text,''), i.edited, coalesce(i.batch,0), o.version
		FROM list_items i JOIN objects o ON o.id=i.object_id AND o.deleted_at IS NULL ORDER BY i.seq`)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var e entry
		k.w.Must(rows.Scan(&e.ID, &e.List, &e.Key, &e.Title, &e.Unit, &e.State, &e.Quantity, &e.Source, &e.Edited, &e.Batch, &e.Version))
		out = append(out, e)
	}
	k.w.Must(rows.Err())
	return out
}

func (k *walk) pick(list ...string) string { return list[k.r.IntN(len(list))] }

var goods = []string{"mouky", "mléka", "vejce", "rýže"}

// export confirms the preview of the week and checks what the list asks for.
func (k *walk) export() {
	s, err := famtest.Try[meals.Shopping](k.w, "adam", "meal_shopping_preview", args{"date": "2026-12-30"})
	if errors.Is(err, domain.ErrForbidden) || s.Week == "" && err == nil {
		return
	}
	k.w.Must(err)
	manual := func() string {
		var out []entry
		for _, e := range k.entries() {
			if e.Source == "" {
				out = append(out, e)
			}
		}
		raw, err := json.Marshal(out)
		k.w.Must(err)
		return string(raw)
	}
	mine := manual()
	if _, ok := k.do(k.pick("adam", "bara"), "meal_shopping_export", args{"date": "2026-12-30", "token": s.Token}); !ok {
		return
	}
	if manual() != mine {
		k.fail("the export touched what people wrote")
	}
	after := famtest.Do[meals.Shopping](k.w, "adam", "meal_shopping_preview", args{"date": "2026-12-30"})
	want := map[string]float64{}
	for _, l := range after.Missing {
		if l.Quantity != nil {
			family, v := entry{Unit: l.Unit, Quantity: l.Quantity}.amount()
			want[lists.NameKey(l.Name)+"|"+family] += v
		}
	}
	open, bought, back := map[string]float64{}, map[string]float64{}, map[string]float64{}
	for _, e := range k.entries() {
		family, v := e.amount()
		key := e.Key + "|" + family
		if e.Source == "" || family == "" || k.unbought[e.ID] {
			continue
		}
		switch {
		case e.State == lists.Bought:
			bought[key] += v
		case e.State == lists.Open && k.restored[e.ID]:
			back[key] += v
		case e.State == lists.Open && !e.Edited:
			open[key] += v
		}
	}
	// Nothing of the plan is asked for twice.
	for key, v := range open {
		most := want[key]
		if !k.touched && !k.stocked {
			most = max(0, most-bought[key])
		}
		if v > max(0, most-back[key])+0.5 {
			k.fail("%s: %v open on the list besides %v returned, the plan needs %v", key, v, back[key], want[key])
		}
	}
	if !k.touched && !k.stocked {
		for key, v := range want {
			if math.Abs(open[key]-v) > 0.5 {
				k.fail("%s: %v open on the list, the plan needs %v", key, open[key], v)
			}
		}
	}
	// Once more counts nothing twice.
	before := k.snapshot()
	d := famtest.Do[lists.Diff](k.w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "token": after.Token})
	if len(d.Added)+len(d.Updated)+len(d.Removed) != 0 || k.snapshot() != before {
		k.fail("a second export changed the list: %+v", d)
	}
}

// onList is a person changing the list: any item, or adding their own.
func (k *walk) onList() {
	entries := k.entries()
	if len(entries) == 0 {
		return
	}
	for _, x := range entries {
		if x.State == lists.Bought {
			k.had[x.ID] = true
		}
	}
	e := entries[k.r.IntN(len(entries))]
	op := k.pick("list_item_check", "list_item_check", "list_item_uncheck", "list_item_remove", "list_item_update", "list_item_merge", "list_item_add")
	a := args{"ids": []string{e.ID}}
	stale := false // the request is older than what was added to the item since
	if k.r.IntN(3) == 0 && op != "list_item_add" && op != "list_item_update" && op != "list_item_merge" {
		at := k.now.Add(-time.Duration(k.r.IntN(8*3600*1000)) * time.Millisecond)
		grown := k.grown[e.ID]
		if !grown.IsZero() && k.r.IntN(2) == 0 {
			bound := 600 * 1000
			if k.r.IntN(2) == 0 {
				bound = 1500
			}
			at = grown.Add(-time.Duration(1+k.r.IntN(bound)) * time.Millisecond)
		}
		layout := time.RFC3339Nano
		if k.r.IntN(2) == 0 {
			layout, at = time.RFC3339, at.Truncate(time.Second)
		}
		a["at"] = at.UTC().Format(layout)
		stale = op != "list_item_uncheck" && e.State == lists.Open && grown.After(at)
	}
	switch op {
	case "list_item_update":
		a = args{"id": e.ID, "version": e.Version, "quantity": 1 + k.r.IntN(5)}
	case "list_item_add":
		a = args{"list": e.List, "items": []args{{"name": k.pick(goods...), "quantity": 1 + k.r.IntN(3), "unit": k.pick("ks", "g", "l")}}}
	case "list_item_merge":
		for _, x := range entries {
			if x.ID != e.ID && x.List == e.List && x.State == lists.Open && x.Key == e.Key {
				a["ids"] = []string{e.ID, x.ID}
				break
			}
		}
		if len(a["ids"].([]string)) < 2 {
			return
		}
	}
	_, ok := k.do(k.pick("adam", "bara"), op, a)
	if ok && stale {
		for _, x := range k.entries() {
			if x.ID == e.ID && x.State != lists.Open {
				k.fail("an older %s took what was added to the item since", op)
			}
		}
	}
	if !ok || op == "list_item_add" {
		return
	}
	k.touched = true
	if op != "list_item_uncheck" {
		return
	}
	for _, x := range k.entries() {
		if x.ID == e.ID && x.State == lists.Open && e.State != lists.Open {
			switch {
			case e.State == lists.Bought || k.had[e.ID]:
				k.unbought[e.ID] = true
			case e.Source != "" && !e.Edited && e.Batch == 0:
				k.restored[e.ID] = true
			}
		}
	}
}

func (k *walk) step() {
	d := time.Duration(k.r.IntN(40*60*1000)) * time.Millisecond
	k.w.Advance(d)
	k.now = k.now.Add(d)
	before := map[string]entry{}
	for _, e := range k.entries() {
		before[e.ID] = e
	}
	defer func() {
		for _, e := range k.entries() {
			old, ok := before[e.ID]
			was, had := old.amount()
			family, has := e.amount()
			if ok && (family != was || has > had) {
				k.grown[e.ID] = k.now
			}
		}
	}()
	switch n := k.r.IntN(20); {
	case n < 5:
		a := args{"date": k.pick("2026-12-30", "2026-12-31", "2027-01-01"), "meal": k.pick("lunch", "dinner")}
		if k.r.IntN(4) > 0 {
			a["recipe"], a["portions"] = k.pick("Palačinky", "Rizoto"), 1+k.r.IntN(5)
		}
		k.do("adam", "meal_plan_set", a)
	case n < 6:
		var id string
		var version int
		name := k.pick("Palačinky", "Rizoto")
		k.w.Must(k.w.Pool.QueryRow(k.t.Context(), `SELECT id::text, version FROM objects WHERE title=$1 AND kind='recipe'`, name).Scan(&id, &version))
		k.do("adam", "recipe_update", args{"id": id, "version": version, "name": name, "portions": 1 + k.r.IntN(3), "ingredients": []args{
			{"text": fmt.Sprintf("%d g mouky", 100*(1+k.r.IntN(5)))}, {"text": k.pick("1 l mléka", "250 ml mléka", "3 vejce", "200 g rýže")},
		}})
	case n < 11:
		k.export()
	case n < 16:
		k.onList()
	case n < 17:
		a := args{"name": k.pick(goods...)}
		if k.r.IntN(3) == 0 {
			a["remove"] = true
		} else if k.r.IntN(3) > 0 {
			a["quantity"], a["unit"] = 1+k.r.IntN(300), k.pick("g", "ml", "ks")
		}
		if _, ok := k.do("adam", "meal_stock_set", a); ok {
			k.stocked = true
		}
	case n < 18:
		module := k.pick(domain.ModMeals, domain.ModLists)
		k.note("module %s off", module)
		k.w.Must(k.w.Runner.SetModule(k.t.Context(), k.w.IDs["adam"], module, false))
		k.onList()
		k.export()
		k.w.Must(k.w.Runner.SetModule(k.t.Context(), k.w.IDs["adam"], module, true))
		k.note("module %s on", module)
	default:
		if k.last != nil {
			k.note("repeat of the last change")
			k.last()
		}
	}
}

// Whatever order the plan, the list and the stock change in, the plan of a week
// is counted once, and what people wrote or bought stays.
func TestAnyOrderCountsThePlanOnce(t *testing.T) {
	for _, seed := range []uint64{1, 3, 4, 13, 169, 192, 267} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := famtest.New(t, catalog)
			w.SetClock("2026-12-30 06:00")
			k := &walk{t: t, w: w, r: rand.New(rand.NewPCG(seed, 15)), seed: seed, now: famtest.Local(t, "2026-12-30 06:00"),
				unbought: map[string]bool{}, restored: map[string]bool{}, had: map[string]bool{}, grown: map[string]time.Time{}}
			w.Advance(12345 * time.Millisecond)
			pancakes(w)
			famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Rizoto", "portions": 4, "ingredients": []args{
				{"text": "300 g rýže"}, {"text": "2 vejce"}}})
			plan(w, "adam", "2026-12-30", "dinner", "Palačinky", 2)
			k.export()
			var known int
			for range 80 {
				k.step()
				if n := len(k.entries()); n < known {
					k.fail("%d items known, %d left", known, n)
				} else {
					known = n
				}
			}
			if k.ok < 30 {
				k.fail("only %d changes went through", k.ok)
			}
		})
	}
}
