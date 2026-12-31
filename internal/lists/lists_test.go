package lists_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/lists"
	"familyhub/internal/ops"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), lists.Ops())
)

type args = famtest.Args

func add(w *famtest.World, who, list string, texts ...string) lists.Added {
	w.T.Helper()
	items := []args{}
	for _, t := range texts {
		items = append(items, args{"text": t})
	}
	a := args{"items": items}
	if list != "" {
		a["list"] = list
	}
	return famtest.Do[lists.Added](w, who, "list_item_add", a)
}

func get(w *famtest.World, who, id string) lists.List {
	w.T.Helper()
	return famtest.Do[lists.List](w, who, "list_get", args{"id": id})
}

func summaries(l lists.List, state string) (out []string) {
	for _, i := range l.Items {
		if i.State == state {
			out = append(out, i.Summary)
		}
	}
	return out
}

func equal(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %q, want %q", got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func share(w *famtest.World, device, object string) {
	w.T.Helper()
	_, err := w.Pool.Exec(ctx, `INSERT INTO publications(principal_id,module,object_id,created_by) VALUES($1,'lists',$2,$3)`,
		w.IDs[device].Principal.ID, object, w.IDs["adam"].Principal.ID)
	w.Must(err)
}

func TestDefaultListAndSumming(t *testing.T) {
	w := famtest.New(t, catalog)
	// Neither a child nor a shared device starts the family's list.
	w.Refused("dite", "list_item_add", args{"items": []args{{"text": "mléko"}}}, domain.ErrForbidden)
	w.Publish("hlas", domain.ModLists)
	w.Refused("hlas", "list_item_add", args{"items": []args{{"text": "mléko"}}}, domain.ErrForbidden)
	w.Refused("cizi", "list_item_add", args{"items": []args{{"text": "mléko"}}}, domain.ErrInvalid)

	first := add(w, "adam", "", "dvě mléka", "půl kila mouky")
	if first.List != lists.DefaultName || len(first.Added) != 2 || first.Added[0].Visibility != "celá rodina" || first.Added[0].Version != 1 {
		t.Fatalf("first: %+v", first)
	}
	second := add(w, "bara", "", "3 mléka", "200 g mouky", "2 l mléka", "polotučné mléko")
	if second.ListID != first.ListID || len(second.Merged) != 2 || len(second.Added) != 2 || len(second.Similar) != 2 {
		t.Fatalf("second: %+v", second)
	}
	equal(t, summaries(get(w, "dite", first.ListID), lists.Open), "mléka (5 ks)", "mouky (0,7 kg)", "mléka (2 l)", "polotučné mléko")
	// Without an amount it is there already; with another note it is another thing.
	third := add(w, "adam", first.ListID, "polotučné mléko")
	if len(third.Present) != 1 || len(third.Added) != 0 {
		t.Fatalf("third: %+v", third)
	}
	// By name, as voice would say it.
	if got := add(w, "dite", "nakup", "rohlík"); got.ListID != first.ListID || len(got.Added) != 1 {
		t.Fatalf("by name: %+v", got)
	}
	w.Refused("adam", "list_item_add", args{"list": "Lidl", "items": []args{{"text": "x"}}}, domain.ErrInvalid)
	w.Refused("adam", "list_item_add", args{"items": []args{{"note": "bez názvu"}}}, domain.ErrInvalid)
}

// The same goods added at once, and the same request repeated, lose nothing and
// double nothing.
func TestConcurrentAndRepeated(t *testing.T) {
	w := famtest.New(t, catalog)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for _, who := range []string{"adam", "bara", "adam", "bara", "adam", "bara", "adam", "bara"} {
		wg.Go(func() {
			_, err := famtest.Try[lists.Added](w, who, "list_item_add", args{"items": []args{{"text": "1 l mléka"}}})
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		w.Must(err)
	}
	all := famtest.Do[lists.Lists](w, "adam", "list_list", nil)
	if len(all.Items) != 1 || all.Items[0].Open != 1 {
		t.Fatalf("lists: %+v", all)
	}
	id := all.Items[0].ID
	equal(t, summaries(get(w, "adam", id), lists.Open), "mléka (8 l)")

	in := args{"items": []args{{"text": "chléb"}, {"text": "2 ks másla"}}, "request_id": "phone-1"}
	a := famtest.Do[lists.Added](w, "adam", "list_item_add", in)
	b := famtest.Do[lists.Added](w, "adam", "list_item_add", in)
	if a.Added[0].ID != b.Added[0].ID {
		t.Error("repeated request added again")
	}
	equal(t, summaries(get(w, "adam", id), lists.Open), "mléka (8 l)", "chléb", "másla (2 ks)")
}

func TestCheckUndoOffline(t *testing.T) {
	w := famtest.New(t, catalog)
	a := add(w, "adam", "", "mléko", "chléb", "vejce")
	milk, bread, eggs := a.Added[0], a.Added[1], a.Added[2]

	done := famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk.ID, bread.ID}, "version": 0})
	if done.Items[0].State != lists.Bought || done.Items[0].BoughtBy != "Adam" || done.Items[0].Version != 2 {
		t.Fatalf("checked: %+v", done.Items[0])
	}
	// Somebody else with the old version: already bought is a success.
	again := famtest.Do[lists.Changed](w, "bara", "list_item_check", args{"ids": []string{milk.ID}, "version": 1})
	if again.Items[0].Version != 2 || again.Items[0].BoughtBy != "Adam" {
		t.Fatalf("again: %+v", again.Items[0])
	}
	w.Advance(time.Minute)
	famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{eggs.ID}})
	// Undo takes back one batch at a time.
	list := a.ListID
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"list": list})
	equal(t, summaries(get(w, "adam", list), lists.Open), "vejce")
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"list": list})
	equal(t, summaries(get(w, "adam", list), lists.Open), "mléko", "chléb", "vejce")

	// A phone that was offline: checked at 19:10, taken back at 19:11, sent in
	// the wrong order.
	w.SetClock("2026-12-30 20:00")
	un := args{"ids": []string{milk.ID}, "at": "2026-12-30T19:11:00+01:00", "request_id": "o-2"}
	ch := args{"ids": []string{milk.ID}, "at": "2026-12-30T19:10:00+01:00", "request_id": "o-1"}
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", un)
	if got := famtest.Do[lists.Changed](w, "adam", "list_item_check", ch); got.Items[0].State != lists.Open {
		t.Fatalf("out of order: %+v", got.Items[0])
	}
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", un)
	famtest.Do[lists.Changed](w, "adam", "list_item_check", ch)
	equal(t, summaries(get(w, "adam", list), lists.Open), "mléko", "chléb", "vejce")
	// A newer check wins and its replay changes nothing.
	ch = args{"ids": []string{milk.ID}, "at": "2026-12-30T19:30:00+01:00", "request_id": "o-3"}
	x := famtest.Do[lists.Changed](w, "adam", "list_item_check", ch)
	y := famtest.Do[lists.Changed](w, "adam", "list_item_check", ch)
	if x.Items[0].State != lists.Bought || y.Items[0].Version != x.Items[0].Version || !x.Items[0].BoughtAt.Equal(famtest.Local(t, "2026-12-30 19:30")) {
		t.Fatalf("replay: %+v %+v", x.Items[0], y.Items[0])
	}
	w.Refused("adam", "list_item_check", args{"ids": []string{bread.ID}, "version": 1}, domain.ErrVersionConflict)
	w.Refused("adam", "list_item_uncheck", args{}, domain.ErrInvalid)

	removed := famtest.Do[lists.Changed](w, "adam", "list_item_remove", args{"ids": []string{bread.ID}})
	if removed.Items[0].State != lists.Removed {
		t.Fatalf("removed: %+v", removed)
	}
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"list": list})
	equal(t, summaries(get(w, "adam", list), lists.Open), "chléb", "vejce")
}

func TestUpdateMergeListChanges(t *testing.T) {
	w := famtest.New(t, catalog)
	a := add(w, "adam", "", "2 l mléka", "mléko", "500 ml mléka polotučného", "1 kg mouky")
	milk, plain, semi, flour := a.Added[0], a.Added[1], a.Added[2], a.Added[3]
	up := famtest.Do[lists.Item](w, "adam", "list_item_update", args{"id": flour.ID, "version": 1, "section": "Pečení", "quantity": 2})
	if up.Summary != "mouky (2 kg)" || up.Section != "Pečení" || up.Version != 2 {
		t.Fatalf("update: %+v", up)
	}
	w.Refused("adam", "list_item_update", args{"id": flour.ID, "version": 1, "note": "x"}, domain.ErrVersionConflict)
	w.Refused("dite", "list_item_update", args{"id": flour.ID, "version": 2, "note": "x"}, domain.ErrForbidden)
	w.Refused("dite", "list_item_remove", args{"ids": []string{flour.ID}}, domain.ErrForbidden)
	w.Refused("adam", "list_item_merge", args{"ids": []string{milk.ID, flour.ID}}, domain.ErrStateConflict)
	// Naming the kept item twice does not merge it into itself.
	m := famtest.Do[lists.Item](w, "adam", "list_item_merge", args{"ids": []string{milk.ID, plain.ID, milk.ID, semi.ID}})
	if m.Summary != "mléka (2,5 l)" || m.State != lists.Open {
		t.Fatalf("merged: %+v", m)
	}
	// Grouped: sections first, the rest after.
	equal(t, summaries(get(w, "adam", a.ListID), lists.Open), "mouky (2 kg)", "mléka (2,5 l)")
	// Undo does not bring back what a merge counted elsewhere.
	famtest.Do[lists.Changed](w, "adam", "list_item_uncheck", args{"list": a.ListID})
	equal(t, summaries(get(w, "adam", a.ListID), lists.Open), "mouky (2 kg)", "mléka (2,5 l)")

	list := get(w, "adam", a.ListID)
	w.Refused("dite", "list_update", args{"id": list.ID, "version": list.Version, "name": "x"}, domain.ErrForbidden)
	s := famtest.Do[lists.Summary](w, "adam", "list_update", args{"id": list.ID, "version": list.Version, "name": "Velký nákup", "archived": true})
	if s.ArchivedAt == nil || s.Default {
		t.Fatalf("archived: %+v", s)
	}
	w.Refused("adam", "list_item_add", args{"list": list.ID, "items": []args{{"text": "x"}}}, domain.ErrStateConflict)
	if n := add(w, "adam", "", "sůl"); n.ListID == list.ID || n.List != lists.DefaultName {
		t.Fatalf("new default: %+v", n)
	}
}

func TestWhoSeesAndMay(t *testing.T) {
	w := famtest.New(t, catalog)
	fam := add(w, "adam", "", "mléko")
	gift := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Dárky", "space": "rodice"})
	secret := add(w, "adam", gift.ID, "kolo")
	own := famtest.Do[lists.Summary](w, "bara", "list_create", args{"name": "Moje"})
	hers := add(w, "bara", own.ID, "parfém")
	w.Refused("dite", "list_create", args{"name": "x", "space": "family"}, domain.ErrForbidden)

	// A child of the family adds and buys; parents' and private lists do not exist.
	c := add(w, "dite", fam.ListID, "banány")
	famtest.Do[lists.Changed](w, "dite", "list_item_check", args{"ids": []string{c.Added[0].ID}})
	for who, hidden := range map[string][]lists.Added{"dite": {secret, hers}, "adam": {hers}, "cizi": {fam, secret, hers}} {
		for _, h := range hidden {
			w.Refused(who, "list_get", args{"id": h.ListID}, domain.ErrNotFound)
			w.Refused(who, "list_item_add", args{"list": h.ListID, "items": []args{{"text": "x"}}}, domain.ErrNotFound)
			w.Refused(who, "list_item_check", args{"ids": []string{h.Added[0].ID}}, domain.ErrNotFound)
			w.Refused(who, "list_item_merge", args{"ids": []string{h.Added[0].ID, h.ListID}}, domain.ErrNotFound)
		}
	}
	if n := len(famtest.Do[lists.Lists](w, "dite", "list_list", nil).Items); n != 1 {
		t.Errorf("child sees %d lists", n)
	}
	// Nothing of a hidden list in the similar suggestions.
	if got := add(w, "dite", fam.ListID, "kolo", "parfém"); len(got.Similar) != 0 || len(got.Present) != 0 {
		t.Fatalf("leak: %+v", got)
	}

	// Shared devices: nothing until published, then only add and buy.
	for _, dev := range []string{"panel", "hlas"} {
		w.Refused(dev, "list_get", args{"id": fam.ListID}, domain.ErrNotFound)
		if n := len(famtest.Do[lists.Lists](w, dev, "list_list", nil).Items); n != 0 {
			t.Errorf("%s sees %d lists before publication", dev, n)
		}
		share(w, dev, fam.ListID)
		v := add(w, dev, fam.ListID, "čaj "+dev)
		famtest.Do[lists.Changed](w, dev, "list_item_check", args{"ids": []string{v.Added[0].ID}})
		famtest.Do[lists.Changed](w, dev, "list_item_uncheck", args{"ids": []string{v.Added[0].ID}})
		w.Refused(dev, "list_item_uncheck", args{"list": fam.ListID}, domain.ErrForbidden)
		w.Refused(dev, "list_item_check", args{"ids": []string{secret.Added[0].ID}}, domain.ErrNotFound)
		w.Refused(dev, "list_item_remove", args{"ids": []string{v.Added[0].ID}}, domain.ErrForbidden)
		if n := len(famtest.Do[lists.Lists](w, dev, "list_list", nil).Items); n != 1 {
			t.Errorf("%s sees %d lists", dev, n)
		}
	}
	// A grant taken away stops the change.
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("bara", "list_item_add", args{"list": fam.ListID, "items": []args{{"text": "x"}}}, domain.ErrNotFound)
}

func export(w *famtest.World, who, list, source string, items ...string) (d lists.Diff) {
	w.T.Helper()
	in := []lists.ItemIn{}
	for _, t := range items {
		in = append(in, lists.ItemIn{Text: t})
	}
	w.Must(w.Runner.Within(ctx, w.IDs[who], "list_item_add", "list.export", ops.Change, func(c *ops.Call) (err error) {
		d, err = lists.AddFrom(ctx, c, list, source, in, nil)
		return err
	}))
	return d
}

func TestAddFrom(t *testing.T) {
	w := famtest.New(t, catalog)
	manual := add(w, "adam", "", "1 l mléka")
	list := manual.ListID
	// Any record can be a source; a meal plan later.
	plan := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "plán"}).ID

	d := export(w, "adam", list, plan, "2 l mléka", "500 g mouky", "sůl", "250 ml mléka", "4 vejce")
	if len(d.Added) != 4 || d.Added[0].Summary != "mléka (2,25 l)" || d.Added[0].SourceID != plan {
		t.Fatalf("first: %+v", d)
	}
	if d := export(w, "adam", list, plan, "2 l mléka", "500 g mouky", "sůl", "250 ml mléka", "4 vejce"); len(d.Added)+len(d.Updated)+len(d.Removed)+len(d.Kept) != 0 || d.Unchanged != 4 {
		t.Fatalf("same again: %+v", d)
	}
	// A manual addition does not flow into what the export owns.
	if got := add(w, "bara", list, "1 kg mouky"); len(got.Added) != 1 || len(got.Similar) != 1 {
		t.Fatalf("manual next to export: %+v", got)
	}
	// Other amounts change only its own open items.
	d = export(w, "adam", list, plan, "3 l mléka", "1 kg mouky", "sůl", "4 vejce")
	if len(d.Updated) != 2 || d.Unchanged != 2 || len(d.Added)+len(d.Removed) != 0 {
		t.Fatalf("changed: %+v", d)
	}
	equal(t, summaries(get(w, "adam", list), lists.Open), "mléka (1 l)", "mléka (3 l)", "mouky (1000 g)", "sůl", "vejce (4 ks)", "mouky (1 kg)")

	// Bought stays; more of it adds the rest, less of it adds nothing.
	var eggs, flour string
	for _, i := range get(w, "adam", list).Items {
		switch i.Summary {
		case "vejce (4 ks)":
			eggs = i.ID
		case "mouky (1000 g)":
			flour = i.ID
		}
	}
	famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{eggs, flour}})
	d = export(w, "adam", list, plan, "3 l mléka", "500 g mouky", "sůl", "8 vejce")
	if len(d.Added) != 1 || d.Added[0].Summary != "vejce (4 ks)" || len(d.Kept) != 1 || d.Kept[0].ID != flour {
		t.Fatalf("after buying: %+v", d)
	}
	rest := d.Added[0].ID
	// The source no longer needs eggs: the open rest goes, the bought stays.
	d = export(w, "adam", list, plan, "3 l mléka", "500 g mouky")
	if len(d.Removed) != 2 {
		t.Fatalf("gone: %+v", d)
	}
	for _, i := range d.Removed {
		if i.ID != rest && i.Title != "sůl" {
			t.Errorf("removed %s", i.Summary)
		}
	}
	// Needed again: only what was not bought yet, and only once.
	d = export(w, "adam", list, plan, "3 l mléka", "500 g mouky", "8 vejce")
	if len(d.Added) != 1 || d.Added[0].Summary != "vejce (4 ks)" {
		t.Fatalf("back: %+v", d)
	}
	// Less than was bought takes the open rest back; more adds only the rest.
	d = export(w, "adam", list, plan, "3 l mléka", "500 g mouky", "2 vejce")
	if len(d.Removed) != 1 {
		t.Fatalf("less than bought: %+v", d)
	}
	if d := export(w, "adam", list, plan, "3 l mléka", "500 g mouky", "2 vejce"); len(d.Added)+len(d.Removed)+len(d.Updated) != 0 {
		t.Fatalf("repeated: %+v", d)
	}
	d = export(w, "adam", list, plan, "3 l mléka", "500 g mouky", "6 vejce")
	if len(d.Added) != 1 || d.Added[0].Summary != "vejce (2 ks)" {
		t.Fatalf("more than bought: %+v", d)
	}
	equal(t, summaries(get(w, "adam", list), lists.Open), "mléka (1 l)", "mléka (3 l)", "mouky (1 kg)", "vejce (2 ks)")
	export(w, "adam", list, plan, "3 l mléka", "500 g mouky")

	// An item edited by a person is theirs.
	for _, i := range get(w, "adam", list).Items {
		if i.SourceID == plan && i.State == lists.Open {
			famtest.Do[lists.Item](w, "adam", "list_item_update", args{"id": i.ID, "version": i.Version, "quantity": 5})
		}
	}
	d = export(w, "adam", list, plan, "4 l mléka", "500 g mouky")
	if len(d.Kept) != 2 || len(d.Updated)+len(d.Added)+len(d.Removed) != 0 { // the edited milk and the bought flour
		t.Fatalf("edited: %+v", d)
	}
	equal(t, summaries(get(w, "adam", list), lists.Open), "mléka (1 l)", "mléka (5 l)", "mouky (1 kg)")

	// A child and a stranger may not export.
	err := w.Runner.Within(ctx, w.IDs["dite"], "list_item_add", "list.export", ops.Change, func(c *ops.Call) error {
		_, err := lists.AddFrom(ctx, c, list, plan, nil, nil)
		return err
	})
	if !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("child exported from a record it cannot see: %v", err)
	}
}

// Items of two lists are refused before anything is locked: two such merges in
// opposite order would otherwise wait for each other (S33).
func TestMergeAcrossListsLocksNothing(t *testing.T) {
	w := famtest.New(t, catalog)
	a := add(w, "adam", "", "mléko")
	other := famtest.Do[lists.Summary](w, "adam", "list_create", args{"name": "Lidl", "space": "family"})
	b := add(w, "adam", other.ID, "mléko")
	tx, err := w.Pool.Begin(ctx)
	w.Must(err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE`, other.ID)
	w.Must(err)
	done := make(chan error, 1)
	go func() {
		_, err := famtest.Try[lists.Item](w, "adam", "list_item_merge", args{"ids": []string{a.Added[0].ID, b.Added[0].ID}})
		done <- err
	}()
	select {
	case err := <-done:
		if domain.AsError(err).Code != domain.ErrStateConflict.Code {
			t.Fatalf("got %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = tx.Rollback(ctx)
		<-done
		t.Fatal("merge waits for the lock of the other list")
	}
}

// A purchase reported later covers what was on the list then, not what was
// added since.
func TestOfflineCheckDoesNotBuyWhatWasAddedSince(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2026-12-30 19:00")
	milk := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 1, "unit": "l"}}}).Added[0]
	bread := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "chleba"}}}).Added[0]
	at := famtest.Local(t, "2026-12-30 19:10").Format(time.RFC3339)
	w.SetClock("2026-12-30 19:15")
	famtest.Do[lists.Added](w, "bara", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 1, "unit": "l"}}})
	w.SetClock("2026-12-30 19:20")
	_, err := famtest.Try[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk.ID}, "at": at})
	if !errors.Is(err, domain.ErrVersionConflict) || !strings.Contains(err.Error(), "2 l") {
		t.Fatal(err)
	}
	got := famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk.ID, bread.ID}, "at": at})
	if got.Items[0].State != lists.Open || got.Items[1].State != lists.Bought || !slices.Equal(got.Stale, []string{milk.ID}) {
		t.Fatalf("%+v", got)
	}
	// Without a time it is bought as it stands now.
	if got := famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk.ID}}); got.Items[0].State != lists.Bought {
		t.Fatalf("%+v", got)
	}
}

// Changing the section or wanting less does not turn an older purchase away.
func TestOfflineCheckHoldsAfterChangesThatAskForNothingMore(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2026-12-30 19:00")
	milk := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 2, "unit": "l"}}}).Added[0]
	at := famtest.Local(t, "2026-12-30 19:10").Format(time.RFC3339)
	w.SetClock("2026-12-30 19:15")
	milk = famtest.Do[lists.Item](w, "bara", "list_item_update", args{"id": milk.ID, "version": milk.Version, "section": "Mléčné"})
	famtest.Do[lists.Item](w, "bara", "list_item_update", args{"id": milk.ID, "version": milk.Version, "quantity": 1})
	if got := famtest.Do[lists.Changed](w, "adam", "list_item_check", args{"ids": []string{milk.ID}, "at": at}); got.Items[0].State != lists.Bought {
		t.Fatalf("%+v", got)
	}
}

// Neither is it taken off the list by somebody who had not seen it grow.
func TestOfflineRemovalKeepsWhatWasAddedSince(t *testing.T) {
	w := famtest.New(t, catalog)
	w.SetClock("2026-12-30 19:00")
	milk := famtest.Do[lists.Added](w, "adam", "list_item_add", args{"items": []args{{"name": "mléko", "quantity": 1, "unit": "l"}}}).Added[0]
	at := famtest.Local(t, "2026-12-30 19:10").Format(time.RFC3339)
	w.SetClock("2026-12-30 19:15")
	famtest.Do[lists.Item](w, "bara", "list_item_update", args{"id": milk.ID, "version": milk.Version, "quantity": 3})
	w.SetClock("2026-12-30 19:20")
	if _, err := famtest.Try[lists.Changed](w, "adam", "list_item_remove", args{"ids": []string{milk.ID}, "at": at}); !errors.Is(err, domain.ErrVersionConflict) {
		t.Fatal(err)
	}
}
