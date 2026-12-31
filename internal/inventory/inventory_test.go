package inventory_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/assets"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/inventory"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var (
	ctx     = context.Background()
	catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), assets.Ops(), inventory.Ops())
)

type args = famtest.Args

func add(w *famtest.World, who, name, typ, in string, more ...args) string {
	w.T.Helper()
	a := args{"name": name, "type": typ}
	if in != "" {
		a["in"] = in
	}
	if in == "" {
		a["space"] = "family"
	}
	for _, m := range more {
		for k, v := range m {
			a[k] = v
		}
	}
	s := famtest.Do[inventory.Saved](w, who, "inventory_create", a)
	if s.Item == nil {
		w.T.Fatalf("asked: %+v", s.Question)
	}
	return s.Item.ID
}

// home is a house with a room, a cabinet and two boxes of the family.
func home(w *famtest.World) (house, room, cabinet, red, blue string) {
	w.T.Helper()
	house = add(w, "adam", "Dům", "house", "")
	room = add(w, "adam", "Dílna", "room", house)
	cabinet = add(w, "adam", "Bílá skříň", "cabinet", room)
	red = add(w, "adam", "Červený box", "box", cabinet)
	blue = add(w, "adam", "Modrý box", "box", cabinet)
	return
}

func find(w *famtest.World, who string, a args) []inventory.Item {
	w.T.Helper()
	return famtest.Do[inventory.List](w, who, "inventory_find", a).Items
}

func count(w *famtest.World, sql string) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(ctx, sql).Scan(&n))
	return n
}

func TestWhereAndMove(t *testing.T) {
	w := famtest.New(t, catalog)
	_, room, _, red, _ := home(w)
	drills := add(w, "adam", "Vrtáky", "thing", red)
	add(w, "adam", "Náhradní klíče", "thing", room, args{"aliases": []string{"rezervní klíče od domu"}})

	got := find(w, "bara", args{"query": "Kam jsem dal náhradní klíče?"})
	if len(got) != 1 || got[0].Where() != "Dům → Dílna" {
		t.Fatalf("%+v", got)
	}
	if got := find(w, "bara", args{"query": "rezervních klíčů"}); len(got) != 1 {
		t.Errorf("alias in another case: %+v", got)
	}

	// One operation resolves both names.
	m := famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": "vrtáky", "to": "modrého boxu", "request_id": "m1"})
	if m.Status != "ok" || m.Item.Where() != "Dům → Dílna → Bílá skříň → Modrý box" {
		t.Fatalf("%+v %q", m.Item, m.Item.Where())
	}
	famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": "vrtáky", "to": "modrého boxu", "request_id": "m1"})
	if n := count(w, `SELECT count(*) FROM inv_moves`); n != 1 {
		t.Errorf("%d moves", n)
	}

	// Ambiguity: one question, nothing written.
	add(w, "adam", "Klíče od garáže", "thing", red)
	add(w, "adam", "Klíče od sklepa", "thing", red)
	before := count(w, `SELECT count(*) FROM object_events`)
	q := famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": "klíče", "to": "modrý box"})
	if q.Status != "question" || len(q.Question.Choices) < 2 || q.Item != nil {
		t.Fatalf("%+v", q)
	}
	q = famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": drills, "to": "box"})
	if q.Status != "question" || q.Question.Field != "to" {
		t.Fatalf("%+v", q)
	}
	if after := count(w, `SELECT count(*) FROM object_events`); after != before {
		t.Error("a question wrote something")
	}

	// Moving the box changes the path of what is in it, without touching it.
	famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": "modrý box", "to": "Dílna"})
	card := famtest.Do[inventory.Card](w, "adam", "inventory_get", args{"id": drills})
	if card.Where() != "Dům → Dílna → Modrý box" || len(card.Moves) != 1 || card.Moves[0].To != "Modrý box" {
		t.Errorf("%+v", card)
	}
	w.Refused("adam", "inventory_move", args{"item": "modrý box", "to": drills}, domain.ErrNotFound) // a thing holds nothing
}

func TestCycles(t *testing.T) {
	w := famtest.New(t, catalog)
	_, _, cabinet, red, blue := home(w)
	famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": blue, "to": red})
	w.Refused("adam", "inventory_move", args{"item": red, "to": blue}, domain.ErrStateConflict)
	famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": blue, "to": cabinet})

	for range 10 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, a := range []args{{"item": red, "to": blue}, {"item": blue, "to": red}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = famtest.Try[inventory.Moved](w, "adam", "inventory_move", a)
			}()
		}
		wg.Wait()
		if (errs[0] == nil) == (errs[1] == nil) {
			t.Fatalf("exactly one must pass: %v", errs)
		}
		famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": red, "to": cabinet})
		famtest.Do[inventory.Moved](w, "adam", "inventory_move", args{"item": blue, "to": cabinet})
	}
}

// A private thing in a shared box must not show anywhere.
func TestPrivateInSharedBox(t *testing.T) {
	w := famtest.New(t, catalog)
	_, _, cabinet, red, blue := home(w)
	secret := add(w, "adam", "Tajný dárek", "thing", red, args{"space": "private:adam"})
	for _, who := range []string{"hlas", "panel"} {
		w.Publish(who, domain.ModInventory)
	}
	for _, who := range []string{"bara", "dite", "cizi", "hlas", "panel"} {
		for _, a := range []args{{}, {"query": "kde je tajný dárek"}, {"in": red}, {"query": "dár"}} {
			raw, _ := json.Marshal(find(w, who, a))
			if strings.Contains(string(raw), "Tajný") {
				t.Errorf("%s sees it in find %v", who, a)
			}
		}
		for _, i := range find(w, who, args{}) {
			if i.ID == red && i.Contents != 0 {
				t.Errorf("%s counts it: %d", who, i.Contents)
			}
		}
		if _, err := famtest.Try[inventory.Card](w, who, "inventory_get", args{"id": secret}); err == nil {
			t.Errorf("%s opens it", who)
		}
	}
	for _, who := range []string{"bara", "dite"} {
		for _, op := range []string{"inventory_get", "record_history"} {
			raw, _ := json.Marshal(famtest.Do[any](w, who, op, args{"id": red}))
			if strings.Contains(string(raw), "Tajný") || strings.Contains(string(raw), secret) {
				t.Errorf("%s: %s of the box tells: %s", who, op, raw)
			}
		}
		raw, _ := json.Marshal(famtest.Do[any](w, who, "record_find", args{"query": "tajný"}))
		if strings.Contains(string(raw), "Tajný") {
			t.Errorf("%s: record_find", who)
		}
		w.Refused(who, "record_history", args{"id": secret}, domain.ErrNotFound)
	}
	// Errors name nothing hidden.
	_, err := famtest.Try[inventory.Moved](w, "bara", "inventory_move", args{"item": "tajný dárek", "to": blue})
	if err == nil || domain.AsError(err).Code != domain.ErrNotFound.Code {
		t.Errorf("%v", err)
	}
	// Discarding the box neither fails nor tells; the thing moves one level up.
	famtest.Do[inventory.Saved](w, "bara", "inventory_update", args{"id": red, "archived": true})
	card := famtest.Do[inventory.Card](w, "adam", "inventory_get", args{"id": secret})
	if card.ParentID != cabinet {
		t.Errorf("parent %q", card.ParentID)
	}
	// A shared thing never goes where not everybody who sees it can look.
	mine := add(w, "adam", "Můj box", "box", "", args{"space": "private:adam"})
	w.Refused("adam", "inventory_move", args{"item": blue, "to": mine}, domain.ErrInvalid)
	w.Refused("adam", "inventory_create", args{"name": "Lano", "in": mine, "space": "family"}, domain.ErrInvalid)
}

func TestWhoMayChange(t *testing.T) {
	w := famtest.New(t, catalog)
	_, room, _, red, blue := home(w)
	drills := add(w, "adam", "Vrtáky", "thing", red)

	w.Refused("dite", "inventory_create", args{"name": "Hračka", "space": "family"}, domain.ErrForbidden)
	w.Refused("dite", "inventory_move", args{"item": drills, "to": blue}, domain.ErrForbidden)
	if len(find(w, "dite", args{"query": "vrtáky"})) != 1 {
		t.Error("a child may ask where things are")
	}
	w.Refused("panel", "inventory_move", args{"item": drills, "to": blue}, domain.ErrForbidden)
	w.Refused("hlas", "inventory_move", args{"item": "vrtáky", "to": "modrý box"}, domain.ErrNotFound) // nothing published
	w.Publish("hlas", domain.ModInventory)
	m := famtest.Do[inventory.Moved](w, "hlas", "inventory_move", args{"item": "vrtáky", "to": "modrého boxu"})
	if m.Status != "ok" {
		t.Fatalf("%+v %q", m.Item, m.Item.Where())
	}

	// Rights removed during use: the repeated request gives nothing either.
	famtest.Do[inventory.Moved](w, "bara", "inventory_move", args{"item": drills, "to": room, "request_id": "r"})
	_, err := w.Pool.Exec(ctx, `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["bara"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("bara", "inventory_move", args{"item": drills, "to": room, "request_id": "r"}, domain.ErrNotFound)
	w.Refused("bara", "inventory_move", args{"item": drills, "to": blue}, domain.ErrNotFound)
	if len(find(w, "bara", args{})) != 0 {
		t.Error("still sees the family")
	}
}

func inbox(w *famtest.World, who string) []string {
	w.T.Helper()
	w.Must((&notify.Worker{Runner: w.Runner}).Tick(ctx))
	var out []string
	for _, n := range famtest.Do[notify.Inbox](w, who, "notice_list", nil).Items {
		out = append(out, n.Title+" | "+n.Body)
	}
	return out
}

func TestLending(t *testing.T) {
	w := famtest.New(t, catalog)
	_, _, _, red, _ := home(w)
	drill := add(w, "adam", "Vrtačka", "thing", red)
	s := famtest.Do[inventory.Saved](w, "adam", "inventory_lend", args{"item": "vrtačku", "to": "Soused", "return_on": "2027-01-05"})
	if s.Reminder == nil || s.Reminder.At == nil || s.Item.LentTo != "Soused" {
		t.Fatalf("%+v", s)
	}
	w.Refused("adam", "inventory_lend", args{"item": drill, "to": "Jiný"}, domain.ErrStateConflict)
	w.Refused("adam", "inventory_lend", args{"item": red, "to": "X", "return_on": "2026-01-01"}, domain.ErrInvalid)
	w.Publish("panel", domain.ModInventory)
	if got := find(w, "panel", args{"lent": true}); len(got) != 1 || got[0].LentTo != "" {
		t.Errorf("panel: %+v", got)
	}
	w.SetClock("2027-01-05 09:01")
	if got := inbox(w, "adam"); !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "Vrácení: Vrtačka") }) {
		t.Errorf("%v", got)
	}
	famtest.Do[inventory.Saved](w, "adam", "inventory_return", args{"item": drill})
	card := famtest.Do[inventory.Card](w, "adam", "inventory_get", args{"id": drill})
	if card.LentOn != nil || len(card.Loans) != 1 || card.Loans[0].ReturnedOn == nil {
		t.Errorf("%+v", card)
	}
	// Returned before the day: nothing rings.
	famtest.Do[inventory.Saved](w, "adam", "inventory_lend", args{"item": drill, "to": "Teta", "return_on": "2027-01-10"})
	famtest.Do[inventory.Saved](w, "adam", "inventory_return", args{"item": drill})
	if n := count(w, `SELECT count(*) FROM notices WHERE state='planned'`); n != 0 {
		t.Errorf("%d still planned", n)
	}
}

func TestAssetCard(t *testing.T) {
	w := famtest.New(t, catalog)
	_, room, _, _, _ := home(w)
	car := famtest.Do[assets.Asset](w, "adam", "asset_create", args{"type": "car", "name": "Modrá Octavia", "space": "family"})
	add(w, "adam", "Náhradní klíč od auta", "thing", room, args{"asset": "modré auto"})
	card := famtest.Do[assets.Card](w, "bara", "asset_get", args{"id": car.ID})
	i := slices.IndexFunc(card.Sections, func(s assets.CardSection) bool { return s.Key == "inventory" })
	if i < 0 || len(card.Sections[i].Items) != 1 || card.Sections[i].Items[0].Meta != "Dům → Dílna" {
		t.Errorf("%+v", card.Sections)
	}
}
