package lists_test

import (
	"errors"
	"slices"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
)

// A purchase or removal made before the list asked for more, however shortly
// before and however the more came, does not take it off. A client that sends
// whole seconds cannot tell the order within one second: it is asked again,
// unless the version shows what it saw.
func TestOldTickWithinASecondOfGrowth(t *testing.T) {
	grow := map[string]func(w *famtest.World, milk lists.Item) lists.Item{
		"add": func(w *famtest.World, milk lists.Item) lists.Item {
			famtest.Do[lists.Added](w, "bara", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 1, "unit": "l"}}})
			return milk
		},
		"update": func(w *famtest.World, milk lists.Item) lists.Item {
			return famtest.Do[lists.Item](w, "bara", "list_item_update", args{"id": milk.ID, "version": milk.Version, "quantity": 2})
		},
		"note": func(w *famtest.World, milk lists.Item) lists.Item {
			return famtest.Do[lists.Item](w, "bara", "list_item_update", args{"id": milk.ID, "version": milk.Version, "note": "bez laktózy"})
		},
		"merge": func(w *famtest.World, milk lists.Item) lists.Item {
			other := famtest.Do[lists.Added](w, "bara", "list_item_add", args{"items": []args{{"name": "mlíko", "quantity": 1, "unit": "l"}}}).Added[0]
			return famtest.Do[lists.Item](w, "bara", "list_item_merge", args{"ids": []string{milk.ID, other.ID}})
		},
	}
	// The purchase happens at 19:10:00.100, the growth at .900.
	for how, more := range grow {
		for _, op := range []string{"list_item_check", "list_item_remove"} {
			for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
				for _, bulk := range []bool{false, true} {
					t.Run(how+" "+op+" "+layout, func(t *testing.T) {
						w := famtest.New(t, catalog)
						w.SetClock("2026-12-30 19:00")
						now := famtest.Local(t, "2026-12-30 19:00")
						pass := func(d time.Duration) { now = now.Add(d); w.Advance(d) }
						milk := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 1, "unit": "l"}}}).Added[0]
						ids := []string{milk.ID}
						if bulk {
							ids = append(ids, famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "chleba"}}}).Added[0].ID)
						}
						pass(10*time.Minute + 100*time.Millisecond)
						at := now.Format(layout)
						pass(800 * time.Millisecond)
						more(w, milk)
						pass(time.Minute)
						got, err := famtest.Try[lists.Changed](w, "adam", op, args{"ids": ids, "at": at})
						if !bulk {
							if !errors.Is(err, domain.ErrVersionConflict) {
								t.Fatal(err, got)
							}
							return
						}
						if err != nil || got.Items[0].State != lists.Open || got.Items[1].State == lists.Open || !slices.Equal(got.Stale, ids[:1]) {
							t.Fatal(err, got)
						}
					})
				}
			}
		}
	}
}

// What the client saw is taken, although its time in whole seconds lies before
// the change it saw; so is a precise time after the change.
func TestTickRightAfterWhatItSaw(t *testing.T) {
	for _, op := range []string{"list_item_check", "list_item_remove"} {
		w := famtest.New(t, catalog)
		w.SetClock("2026-12-30 19:00")
		now := famtest.Local(t, "2026-12-30 19:00")
		pass := func(d time.Duration) { now = now.Add(d); w.Advance(d) }
		add := func(name string) lists.Item {
			return famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": name, "quantity": 1, "unit": "l"}}}).Added[0]
		}
		milk, juice := add("mléko"), add("džus")
		pass(10*time.Minute + 100*time.Millisecond)
		milk = famtest.Do[lists.Item](w, "adam", "list_item_update", args{"id": milk.ID, "version": milk.Version, "quantity": 2})
		juice = famtest.Do[lists.Item](w, "adam", "list_item_update", args{"id": juice.ID, "version": juice.Version, "quantity": 2})
		pass(800 * time.Millisecond)
		precise, whole := now.Format(time.RFC3339Nano), now.Format(time.RFC3339)
		pass(time.Minute)
		for _, a := range []args{{"ids": []string{milk.ID}, "at": precise}, {"ids": []string{juice.ID}, "at": whole, "version": juice.Version}} {
			if got := famtest.Do[lists.Changed](w, "adam", op, a); got.Items[0].State == lists.Open {
				t.Fatalf("%s %v: %+v", op, a, got)
			}
		}
		// The same for the state: returned at .100, ticked at .900.
		w.SetClock("2026-12-30 20:00")
		now = famtest.Local(t, "2026-12-30 20:00")
		tea := add("čaj")
		famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{tea.ID}})
		pass(100 * time.Millisecond)
		tea = famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"ids": []string{tea.ID}}).Items[0]
		pass(800 * time.Millisecond)
		a := args{"ids": []string{tea.ID}, "at": now.Format(time.RFC3339), "version": tea.Version}
		if got := famtest.Do[lists.Changed](w, "adam", op, a); got.Items[0].State == lists.Open {
			t.Fatalf("%s after return: %+v", op, got)
		}
	}
}
