package lists_test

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
)

type row struct {
	ID, List, Key, Note, Unit, State string
	Quantity                         *float64
	StateAt                          *time.Time
	Batch                            int64
	Version                          int
}

// amount is the quantity in base units of its family.
func (r row) amount() (family string, total float64) {
	family, total = r.Unit, 0
	factor := 1.0
	switch r.Unit {
	case "kg":
		family, factor = "g", 1000
	case "l":
		family, factor = "ml", 1000
	}
	if r.Quantity != nil {
		total = *r.Quantity * factor
	} else {
		family = "-"
	}
	return family, total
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
	lists []string
	// grown is when an item last asked for more or for something else.
	grown map[string]time.Time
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
		for _, ok := range []*domain.Error{domain.ErrStateConflict, domain.ErrForbidden, domain.ErrVersionConflict} {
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

// snapshot is the rows with their values, not the addresses of them.
func (k *walk) snapshot() string {
	raw, err := json.Marshal(k.rows())
	k.w.Must(err)
	return string(raw)
}

func (k *walk) rows() (out []row) {
	rows, err := k.w.Pool.Query(ctx, `SELECT o.id::text, i.list_id::text, i.match_key, i.note, i.unit, i.state, i.quantity::float8,
		i.state_at, coalesce(i.batch,0), o.version FROM list_items i JOIN objects o ON o.id=i.object_id AND o.deleted_at IS NULL
		ORDER BY i.seq`)
	k.w.Must(err)
	defer rows.Close()
	for rows.Next() {
		var r row
		k.w.Must(rows.Scan(&r.ID, &r.List, &r.Key, &r.Note, &r.Unit, &r.State, &r.Quantity, &r.StateAt, &r.Batch, &r.Version))
		if r.StateAt != nil {
			at := r.StateAt.UTC()
			r.StateAt = &at
		}
		out = append(out, r)
	}
	k.w.Must(rows.Err())
	return out
}

// open sums what is to be bought by list, name, note and kind of unit.
func open(rows []row) map[string]float64 {
	out := map[string]float64{}
	for _, r := range rows {
		if r.State == lists.Open {
			family, total := r.amount()
			key := r.List + "|" + r.Key + "|" + r.Note + "|" + family
			out[key] = math.Round((out[key]+total)*1000) / 1000
		}
	}
	return out
}

func (k *walk) pick(list ...string) string { return list[k.r.IntN(len(list))] }

func (k *walk) some(rows []row, n int) (out []row) {
	for _, i := range k.r.Perm(len(rows))[:min(n, len(rows))] {
		out = append(out, rows[i])
	}
	return out
}

func (k *walk) add() {
	name := k.pick("mléko", "mouka", "vejce", "rohlík")
	unit := k.pick("", "ks", "g", "kg", "ml", "l", "bal")
	item := args{"name": name}
	var want float64
	family := "-"
	if k.r.IntN(4) > 0 {
		q := float64(1+k.r.IntN(6)) / 2
		item["quantity"], item["unit"] = q, unit
		if unit == "" {
			unit = "ks"
		}
		family, want = row{Unit: unit, Quantity: &q}.amount()
	}
	note := ""
	if k.r.IntN(5) == 0 {
		note = k.pick("bio", "polotučné")
		item["note"] = note
	}
	list := k.pick(k.lists...)
	before := k.rows()
	if !k.do(k.pick("adam", "bara", "dite"), "list_item_add", args{"list": list, "items": []args{item}}) {
		return
	}
	after := k.rows()
	// The request adds exactly its amount, to its own name and kind of unit.
	had, has := open(before), open(after)
	var grew []string
	for key, v := range has {
		old, known := had[key]
		if !known || v != old {
			grew = append(grew, key)
			if family != "-" && math.Abs(v-old-want) > 0.5 || !strings.HasPrefix(key, list+"|") || !strings.HasSuffix(key, "|"+note+"|"+family) {
				k.fail("added %v %s: %q went from %v to %v", want, family, key, old, v)
			}
		}
	}
	// Something without an amount may be there already.
	// Half a gram or millilitre is below the three decimals of a kilo or litre.
	if len(grew) > 1 || family != "-" && want > 0.5 && len(grew) != 1 {
		k.fail("one addition changed %q", grew)
	}
	for key := range had {
		if _, ok := has[key]; !ok {
			k.fail("%q is gone after an addition", key)
		}
	}
}

// move checks, removes or returns items, now or reporting what was done offline
// some hours ago: the newer wish holds, whatever order they arrive in.
func (k *walk) move(last map[string]time.Time) {
	rows := k.rows()
	if len(rows) == 0 {
		return
	}
	op := k.pick("list_item_check", "list_item_check", "list_item_uncheck", "list_item_remove", "batch")
	a := args{}
	var chosen []row
	if op == "batch" {
		op = "list_item_uncheck"
		list, latest := k.pick(k.lists...), int64(0)
		for _, r := range rows {
			if r.List == list && r.State != lists.Open {
				latest = max(latest, r.Batch)
			}
		}
		for _, r := range rows {
			if latest != 0 && r.List == list && r.Batch == latest && r.State != lists.Open {
				chosen = append(chosen, r)
			}
		}
		a["list"] = list
	} else {
		chosen = k.some(rows, 1+k.r.IntN(3))
		var ids []string
		for _, r := range chosen {
			ids = append(ids, r.ID)
		}
		a["ids"] = ids
		if len(ids) == 1 && k.r.IntN(2) == 0 {
			a["version"] = max(1, chosen[0].Version-k.r.IntN(2))
		}
	}
	when := k.now
	if k.r.IntN(3) == 0 {
		when = k.now.Add(-time.Duration(k.r.IntN(8*3600*1000)) * time.Millisecond)
		// Often just before what was added: a phone that was offline then.
		if len(chosen) > 0 && !k.grown[chosen[0].ID].IsZero() && k.r.IntN(2) == 0 {
			when = k.grown[chosen[0].ID].Add(-time.Duration(1+k.r.IntN(k.pickInt(1500, 600*1000))) * time.Millisecond)
		}
		layout := time.RFC3339Nano
		if k.r.IntN(2) == 0 {
			layout, when = time.RFC3339, when.Truncate(time.Second)
		}
		a["at"] = when.UTC().Format(layout)
	}
	before := k.rows()
	if !k.do(k.pick("adam", "bara", "dite"), op, a) {
		return
	}
	to := map[string]string{"list_item_check": lists.Bought, "list_item_uncheck": lists.Open, "list_item_remove": lists.Removed}[op]
	moved := map[string]bool{}
	for _, r := range chosen {
		// A purchase or removal older than what was added does not cover it.
		// The version it saw settles what whole seconds cannot.
		seen := a["version"] == r.Version
		stale := a["at"] != nil && !seen && to != lists.Open && r.State == lists.Open && k.grown[r.ID].After(when)
		moved[r.ID] = (!when.Before(last[r.ID]) || seen && last[r.ID].Sub(when) < time.Second) && !stale
		if moved[r.ID] && when.After(last[r.ID]) {
			last[r.ID] = when
		}
	}
	for i, r := range k.rows() {
		want := before[i].State
		if moved[r.ID] {
			want = to
		}
		if r.State != want {
			k.fail("%s is %s, should be %s (asked for %s, newest %s)", r.ID, r.State, want, when, last[r.ID])
		}
		if _, was := r.amount(); func() float64 { _, v := before[i].amount(); return v }() != was {
			k.fail("%s changed its amount when moved", r.ID)
		}
	}
}

func (k *walk) merge(last map[string]time.Time) {
	list := k.pick(k.lists...)
	var there []row
	for _, r := range k.rows() {
		if r.List == list && r.State == lists.Open {
			there = append(there, r)
		}
	}
	if len(there) < 2 {
		return
	}
	// Mostly of one name, as a person would.
	first := there[k.r.IntN(len(there))]
	chosen := []row{first}
	for _, r := range there {
		if r.ID != first.ID && r.Key == first.Key && len(chosen) < 3 {
			chosen = append(chosen, r)
		}
	}
	if len(chosen) < 2 {
		chosen = k.some(there, 2)
	}
	ids, total, families := []string{}, 0.0, map[string]bool{}
	for _, r := range chosen {
		ids = append(ids, r.ID)
		family, v := r.amount()
		total += v
		if family != "-" {
			families[family] = true
		}
	}
	before := k.rows()
	if !k.do(k.pick("adam", "bara"), "list_item_merge", args{"ids": ids}) {
		return
	}
	if len(families) > 1 {
		k.fail("summed different kinds of units: %v", families)
	}
	for i, r := range k.rows() {
		switch {
		case r.ID == ids[0]:
			if _, v := r.amount(); math.Abs(v-total) > 0.5 /* quantities keep three decimals of the unit */ || r.State != lists.Open {
				k.fail("merged %v, the item has %v", total, v)
			}
		case func() bool {
			for _, id := range ids[1:] {
				if id == r.ID {
					return true
				}
			}
			return false
		}():
			if r.State != lists.Removed {
				k.fail("%s counted and still %s", r.ID, r.State)
			}
			last[r.ID] = k.now
		case !reflect.DeepEqual(r, before[i]):
			k.fail("merge changed another item %s", r.ID)
		}
	}
}

func (k *walk) step(last map[string]time.Time) {
	k.pass(time.Duration(k.r.IntN(2*3600*1000)) * time.Millisecond)
	switch n := k.r.IntN(20); {
	case n < 6:
		k.add()
	case n < 13:
		k.move(last)
	case n < 14:
		k.merge(last)
	case n < 16:
		if rows := k.rows(); len(rows) > 0 {
			r := rows[k.r.IntN(len(rows))]
			k.do("adam", "list_item_update", args{"id": r.ID, "version": r.Version, "quantity": 1 + k.r.IntN(3), "unit": k.pick("ks", "g", "l")})
		}
	case n < 18:
		k.note("module lists off")
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], domain.ModLists, false))
		k.add()
		k.move(last)
		k.w.Must(k.w.Runner.SetModule(ctx, k.w.IDs["adam"], domain.ModLists, true))
		k.note("module lists on")
	default:
		if k.last != nil {
			k.note("repeat of the last change")
			k.last()
		}
	}
}

// Whatever order requests arrive in, nothing gets lost, the newer wish holds,
// a repeated request adds nothing and only like units are summed.
func TestAnyOrderKeepsTheShoppingList(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3, 4} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			w := famtest.New(t, catalog)
			w.SetClock("2026-12-30 06:00")
			k := &walk{t: t, w: w, r: rand.New(rand.NewPCG(seed, 8)), seed: seed, now: famtest.Local(t, "2026-12-30 06:00")}
			k.pass(12345 * time.Millisecond)
			for _, name := range []string{"Lidl", "Drogerie"} {
				k.lists = append(k.lists, famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": name, "space": "family"}).ID)
			}
			last, known := map[string]time.Time{}, map[string]bool{}
			k.grown = map[string]time.Time{}
			for range 120 {
				had := map[string]row{}
				for _, r := range k.rows() {
					had[r.ID] = r
				}
				k.step(last)
				rows := k.rows()
				for _, r := range rows {
					old, ok := had[r.ID]
					was, before := old.amount()
					family, now := r.amount()
					if ok && (family != was || now > before || r.Note != old.Note || r.Key != old.Key) {
						k.grown[r.ID] = k.now
					}
				}
				here := map[string]bool{}
				for _, r := range rows {
					here[r.ID] = true
					known[r.ID] = true
				}
				if len(here) != len(known) {
					k.fail("%d items known, %d left", len(known), len(here))
				}
			}
			if k.ok < 40 {
				k.fail("only %d changes went through", k.ok)
			}
		})
	}
}

// pickInt is one of the two bounds of a random offset.
func (k *walk) pickInt(a, b int) int {
	if k.r.IntN(2) == 0 {
		return a
	}
	return b
}
