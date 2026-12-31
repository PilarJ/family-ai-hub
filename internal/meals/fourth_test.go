package meals_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/meals"
	"familyhub/internal/ops"
)

func eggs(w *famtest.World, portions int) {
	w.T.Helper()
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Vejce", "portions": 2, "ingredients": []args{{"text": "2 vejce"}}})
	plan(w, "adam", "2026-12-30", "dinner", "Vejce", portions)
}

// listState is everything the shopping lists hold about their items.
func listState(w *famtest.World) (out string) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(w.T.Context(), `SELECT coalesce((SELECT string_agg(to_jsonb(i)::text||o.version, ';' ORDER BY i.seq)
			FROM list_items i JOIN objects o ON o.id=i.object_id),'')
		|| coalesce((SELECT string_agg(to_jsonb(x)::text, ';' ORDER BY x.list_id, x.source_id, x.item_key) FROM list_exports x),'')`).Scan(&out))
	return out
}

// E2: confirming a stock writes nothing on the lists, neither without the right
// to them nor into the trace of somebody else's private week, and the need is
// still right.
func TestStockWritesNothingOnTheLists(t *testing.T) {
	w := famtest.New(t, catalog)
	eggs(w, 2)
	list := export(w, "adam", preview(w).Token).ListID
	famtest.Do[meals.Recipe](w, "bara", "recipe_create", args{"name": "Moje vejce", "portions": 1, "space": "private:bara",
		"ingredients": []args{{"text": "2 vejce"}}})
	famtest.Do[obj](w, "bara", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "recipe": "Moje vejce", "portions": 1, "space": "private:bara"})
	s := famtest.Do[obj](w, "bara", "meal_shopping_preview", args{"date": "2026-12-30", "space": "private:bara", "list": list})
	famtest.Do[obj](w, "bara", "meal_shopping_export", args{"date": "2026-12-30", "space": "private:bara", "list": list, "token": s["token"]})
	check(w, list, "vejce")
	w.Advance(time.Hour)

	_, err := w.Pool.Exec(t.Context(), `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["bara"].Principal.ID, []string{"meal_stock_set"})
	w.Must(err)
	before := listState(w)
	famtest.Do[obj](w, "bara", "meal_stock_set", args{"name": "vejce", "quantity": 2})
	_, err = w.Pool.Exec(t.Context(), `UPDATE settings SET value = value || '{"lists":false}' WHERE key='modules'`)
	w.Must(err)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 3})
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 2})
	if after := listState(w); after != before {
		t.Fatalf("the lists were written:\n%s\n%s", before, after)
	}
	_, err = w.Pool.Exec(t.Context(), `UPDATE settings SET value = value || '{"lists":true}' WHERE key='modules'`)
	w.Must(err)

	// Two bought and now at home: they count once.
	equal(t, missing(preview(w)))
	plan(w, "adam", "2026-12-30", "dinner", "Vejce", 4)
	equal(t, missing(preview(w)), "vejce (2 ks)")
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), "vejce (2 ks)")
}

// E5: the same state confirmed twice changes nothing.
func TestSameStockTwice(t *testing.T) {
	w := famtest.New(t, catalog)
	eggs(w, 2)
	list := export(w, "adam", preview(w).Token).ListID
	check(w, list, "vejce")
	plan(w, "adam", "2026-12-30", "dinner", "Vejce", 4)
	export(w, "adam", preview(w).Token)
	check(w, list, "vejce")
	w.Advance(time.Hour)

	set := func() *meals.Record {
		return famtest.Do[meals.StockList](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 2}).Changed
	}
	first := set()
	token := preview(w).Token
	w.Advance(time.Hour)
	if again := set(); *again != *first {
		t.Fatalf("the second confirmation changed the record: %+v %+v", first, again)
	}
	s := preview(w)
	if s.Token != token {
		t.Fatalf("the preview changed: %+v", s)
	}
	export(w, "adam", s.Token)
	equal(t, open(w, list))
}

// What was at home before the shopping is counted beside what was bought then,
// and a stock that ran out is asked for again.
func TestStockBeforeShoppingAndRunOut(t *testing.T) {
	w := famtest.New(t, catalog)
	eggs(w, 4)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 2})
	list := export(w, "adam", preview(w).Token).ListID
	equal(t, open(w, list), "vejce (2 ks)")
	w.Advance(time.Hour)
	check(w, list, "vejce")
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list))
	w.Advance(time.Hour)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "remove": true})
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), "vejce (4 ks)")
}

// E6: a default list made after the preview was checked is not written into.
func TestDefaultListMadeMeanwhile(t *testing.T) {
	w := famtest.New(t, catalog)
	eggs(w, 2)
	token := preview(w).Token
	ctx := t.Context()
	done := make(chan error, 1)
	err := w.Runner.System(ctx, func(c *ops.Call) error {
		bara := c.As(w.IDs["bara"])
		added, err := lists.Add(ctx, bara, lists.AddIn{Items: []lists.ItemIn{{Text: "papír"}}})
		if err != nil {
			return err
		}
		name := "Bářin"
		if _, err := lists.UpdateList(ctx, bara, lists.UpdateListIn{ID: added.ListID, Version: 1, Name: &name}); err != nil {
			return err
		}
		go func() {
			_, err := famtest.Try[lists.Diff](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "token": token})
			done <- err
		}()
		return blocked(ctx, w)
	})
	w.Must(err)
	var got *domain.Error
	if err := <-done; !errors.As(err, &got) || got.Code != domain.ErrVersionConflict.Code {
		t.Fatalf("written into a list nobody confirmed: %v", err)
	}
}

// blocked waits until another transaction waits for a lock.
func blocked(ctx context.Context, w *famtest.World) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for n := 0; n == 0; {
		if err := w.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n); err != nil {
			return err
		}
	}
	return nil
}

// E12: the answer to a removal is repeated only to who may still be there.
func TestRepeatedRemovalChecksTheSpace(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[obj](w, "adam", "meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}, "space": "rodice"})
	in := args{"who": "Dítě", "space": "rodice", "request_id": "r"}
	famtest.Do[obj](w, "adam", "meal_restriction_set", in)
	famtest.Do[obj](w, "adam", "meal_restriction_set", in)
	_, err := w.Pool.Exec(t.Context(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["adam"].Principal.ID, w.Spaces["rodice"])
	w.Must(err)
	w.Refused("adam", "meal_restriction_set", in, domain.ErrNotFound)
}

// D1: an export into a list of another space leaves no trace in the week.
func TestExportElsewhereLeavesTheWeek(t *testing.T) {
	w := famtest.New(t, catalog)
	eggs(w, 2)
	mine := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Moje"}).ID
	before := famtest.Do[meals.Week](w, "bara", "meal_plan_get", nil).Version
	s := shopping(w, "adam", args{"list": mine})
	famtest.Do[obj](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "list": mine, "token": s["token"]})
	var n int
	w.Must(w.Pool.QueryRow(t.Context(), `SELECT count(*) FROM object_events WHERE action='exported'`).Scan(&n))
	if after := famtest.Do[meals.Week](w, "bara", "meal_plan_get", nil).Version; n != 0 || after != before {
		t.Fatalf("the shared week tells of the private export: %d events, version %d -> %d", n, before, after)
	}
}

// E12: nor to who lost the right to read what was removed.
func TestRepeatedRemovalChecksTheReadingRight(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[obj](w, "adam", "meal_restriction_set", args{"who": "Dítě", "avoid": []string{"lepek"}})
	in := args{"who": "Dítě", "request_id": "r"}
	famtest.Do[obj](w, "adam", "meal_restriction_set", in)
	famtest.Do[obj](w, "adam", "meal_restriction_set", in)
	_, err := w.Pool.Exec(t.Context(), `UPDATE principals SET allowed_tools=$2 WHERE id=$1`, w.IDs["adam"].Principal.ID,
		[]string{"meal_restriction_set"})
	w.Must(err)
	w.Refused("adam", "meal_restriction_set", in, domain.ErrNotFound)
}

// G1: a stock counts only for what was bought before it was confirmed.
func TestLaterStockDoesNotSettleEarlierPurchases(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 2})
	w.Advance(time.Hour)
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Moje vejce", "portions": 1, "space": "private:adam",
		"ingredients": []args{{"text": "6 vejce"}}})
	famtest.Do[obj](w, "adam", "meal_plan_set", args{"date": "2026-12-30", "meal": "dinner", "recipe": "Moje vejce", "portions": 1, "space": "private:adam"})
	list := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Moje"}).ID
	mine := func() {
		t.Helper()
		s := shopping(w, "adam", args{"space": "private:adam", "list": list})
		famtest.Do[obj](w, "adam", "meal_shopping_export", args{"date": "2026-12-30", "space": "private:adam", "list": list, "token": s["token"]})
	}
	mine()
	equal(t, open(w, list), "vejce (4 ks)")
	w.Advance(time.Hour)
	check(w, list, "vejce")
	w.Advance(time.Hour)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "vejce", "quantity": 1, "space": "private:adam"})
	mine()
	equal(t, open(w, list))
}

// G2: a name with the separator of the keys is bought and at home like any other.
func TestNameWithABar(t *testing.T) {
	w := famtest.New(t, catalog)
	famtest.Do[meals.Recipe](w, "adam", "recipe_create", args{"name": "Směs", "portions": 1,
		"ingredients": []args{{"name": "| arašídy", "quantity": 2}}})
	plan(w, "adam", "2026-12-30", "dinner", "Směs", 2) // four needed
	list := export(w, "adam", preview(w).Token).ListID
	w.Advance(time.Hour)
	for _, i := range famtest.Do[lists.List](w, "adam", "list_get", args{"id": list}).Items {
		famtest.Do[obj](w, "adam", "list_item_check", args{"ids": []string{i.ID}})
	}
	w.Advance(time.Hour)
	famtest.Do[obj](w, "adam", "meal_stock_set", args{"name": "| arašídy", "quantity": 2})
	plan(w, "adam", "2026-12-30", "dinner", "Směs", 3) // six needed now
	equal(t, missing(preview(w)), "| arašídy (4 ks)")
	export(w, "adam", preview(w).Token)
	equal(t, open(w, list), "| arašídy (2 ks)")
}
