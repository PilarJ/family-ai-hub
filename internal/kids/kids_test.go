package kids_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"familyhub/internal/agenda"
	"familyhub/internal/core"
	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/kids"
	"familyhub/internal/notify"
	"familyhub/internal/ops"
	"familyhub/internal/todo"
)

var catalog = ops.NewCatalog(core.Ops(), agenda.Ops(), notify.Ops(), todo.Ops(), kids.Ops())

type args = famtest.Args

// world has two children: dite and eva.
func world(t *testing.T) *famtest.World {
	w := famtest.New(t, catalog)
	w.AddChild("eva", "Eva")
	return w
}

func chore(w *famtest.World, in args) []kids.Chore {
	w.T.Helper()
	a := args{"title": "Uklidit hračky", "icon": "toys", "children": []string{"dite"}, "points": 5, "due": "2026-12-30"}
	for k, v := range in {
		a[k] = v
	}
	return famtest.Do[kids.Chores](w, "adam", "kids_chore_create", a).Items
}

func board(w *famtest.World, who string) kids.Board {
	w.T.Helper()
	return famtest.Do[kids.Board](w, who, "kids_board", nil)
}

func of(w *famtest.World, name string) kids.ChildBoard {
	w.T.Helper()
	for _, b := range board(w, "adam").Children {
		if b.Name == name {
			return b
		}
	}
	w.T.Fatalf("no child %s", name)
	return kids.ChildBoard{}
}

func balance(w *famtest.World, name string) int {
	w.T.Helper()
	return *of(w, name).Balance
}

func only(w *famtest.World, name string) kids.Card {
	w.T.Helper()
	cards := of(w, name).Chores
	if len(cards) != 1 {
		w.T.Fatalf("%s: %+v", name, cards)
	}
	return cards[0]
}

func count(w *famtest.World, sql string) (n int) {
	w.T.Helper()
	w.Must(w.Pool.QueryRow(context.Background(), sql).Scan(&n))
	return n
}

// Whoever ticks and however, points come once by the rule of approval.
func TestSamePointsFromEveryWay(t *testing.T) {
	for _, way := range []struct{ who, op string }{
		{"dite", "kids_done"}, {"dite", "todo_complete"}, {"panel", "todo_complete"}, {"panel", "kids_done"}, {"hlas", "kids_done"},
	} {
		t.Run(way.who+" "+way.op, func(t *testing.T) {
			w := world(t)
			w.Publish("panel", domain.ModKids)
			w.Publish("hlas", domain.ModKids)
			if way.op == "todo_complete" {
				w.Publish("panel", domain.ModTodo)
			}
			chore(w, args{"approval": true})
			chore(w, args{"title": "Zuby", "icon": "teeth", "points": 2})
			cards := of(w, "dite").Chores
			if len(cards) != 2 {
				t.Fatalf("cards: %+v", cards)
			}
			for _, k := range cards {
				famtest.Do[any](w, way.who, way.op, args{"id": k.TaskID})
				famtest.Do[any](w, way.who, way.op, args{"id": k.TaskID})
			}
			b := of(w, "dite")
			if *b.Balance != 2 || b.Chores[0].State != kids.Waiting || b.Chores[1].State != kids.Finished {
				t.Fatalf("%d %+v", *b.Balance, b.Chores)
			}
			if p := board(w, "bara").Waiting; len(p) != 1 || p[0].Title != "Uklidit hračky" {
				t.Fatalf("waiting: %+v", p)
			}
			famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": cards[0].TaskID, "approve": true, "round": 1})
			if balance(w, "dite") != 7 {
				t.Fatal(balance(w, "dite"))
			}
		})
	}
}

func TestParentsApproveAtOnceAndReopen(t *testing.T) {
	w := world(t)
	chore(w, args{"approval": true})
	id := only(w, "dite").TaskID
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": id})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, who := range []string{"adam", "bara"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = famtest.Try[kids.Ticked](w, who, "kids_approve", args{"id": id, "approve": true, "round": 1})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		w.Must(err)
	}
	if balance(w, "dite") != 5 || count(w, `SELECT count(*) FROM kids_points`) != 1 {
		t.Fatalf("%d", balance(w, "dite"))
	}
	w.Refused("bara", "kids_approve", args{"id": id, "approve": false, "round": 1}, domain.ErrStateConflict)
	// The child cannot take back what a parent approved.
	w.Refused("dite", "kids_undo", args{"id": id}, domain.ErrForbidden)
	w.Refused("dite", "todo_reopen", args{"id": id}, domain.ErrForbidden)
	// A parent can; history stays and the balance is right, also the second time.
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": id})
	famtest.Do[any](w, "adam", "todo_reopen", args{"id": id})
	if balance(w, "dite") != 0 || only(w, "dite").State != kids.Todo {
		t.Fatalf("reopened: %d", balance(w, "dite"))
	}
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": id})
	famtest.Do[kids.Ticked](w, "bara", "kids_approve", args{"id": id, "approve": true, "round": 2})
	h := famtest.Do[kids.History](w, "dite", "kids_points", nil)
	if h.Balance != 5 || len(h.Items) != 3 || h.Items[1].Delta != -5 {
		t.Fatalf("history: %+v", h)
	}
	// Returned by a parent: open again, no points.
	chore(w, args{"title": "Kytky", "icon": "plants", "approval": true})
	var k kids.Card
	for _, x := range of(w, "dite").Chores {
		if x.Title == "Kytky" {
			k = x
		}
	}
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": k.TaskID})
	famtest.Do[kids.Ticked](w, "bara", "kids_approve", args{"id": k.TaskID, "approve": false, "round": 1})
	if got := famtest.Do[todo.Todo](w, "adam", "todo_get", args{"id": k.TaskID}); got.Status != todo.Open || balance(w, "dite") != 5 {
		t.Fatalf("returned: %s", got.Status)
	}
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": k.TaskID})
	famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": k.TaskID, "approve": true, "round": 2})
	if balance(w, "dite") != 10 {
		t.Fatal(balance(w, "dite"))
	}
}

func TestSiblingsAndRules(t *testing.T) {
	w := world(t)
	mine := chore(w, nil)[0]
	chore(w, args{"children": []string{"eva"}, "title": "Postel", "icon": "bed", "repeat": args{"freq": "daily"}})
	eva := only(w, "eva")
	if b := board(w, "dite"); len(b.Children) != 1 || b.Children[0].Name != "dite" || b.Chores != nil || b.Waiting != nil {
		t.Fatalf("child sees: %+v", b)
	}
	w.Refused("dite", "kids_done", args{"id": eva.TaskID}, domain.ErrForbidden)
	w.Refused("dite", "todo_complete", args{"id": eva.TaskID}, domain.ErrForbidden)
	w.Refused("dite", "kids_points", args{"child": "eva"}, domain.ErrInvalid)
	w.Refused("dite", "kids_chore_update", args{"id": mine.ID, "version": mine.Version, "points": 500}, domain.ErrForbidden)
	w.Refused("dite", "kids_points_adjust", args{"child": "dite", "delta": 5, "reason": "x"}, domain.ErrForbidden)
	w.Refused("dite", "kids_reward_save", args{"title": "x", "icon": "gift", "price": 1}, domain.ErrForbidden)
	w.Refused("dite", "todo_update", args{"id": eva.TaskID, "version": 1, "title": "x"}, domain.ErrForbidden)
	w.Refused("cizi", "kids_done", args{"id": eva.TaskID}, domain.ErrNotFound)
	// A task of the child's own about the chore earns nothing.
	own := famtest.Do[todo.Todo](w, "dite", "todo_create", args{"title": "podvod", "about": mine.ID, "assignees": []string{"dite"}})
	famtest.Do[any](w, "dite", "todo_complete", args{"id": own.ID})
	if balance(w, "dite") != 0 {
		t.Fatal("points for an own task")
	}
	// Tasks prepared ahead cannot be ticked early.
	var later string
	for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", nil).Items {
		if x.Title == "Postel" && x.DueDate.String() == "2027-01-02" {
			later = x.ID
		}
	}
	w.Refused("eva", "todo_complete", args{"id": later}, domain.ErrInvalid)
	// Missed days do not pile up on the child.
	w.SetClock("2027-01-03 08:00")
	k := only(w, "eva")
	famtest.Do[kids.Ticked](w, "eva", "kids_done", args{"id": k.TaskID})
	if b := of(w, "eva"); len(b.Chores) != 1 || b.Chores[0].State != kids.Finished || *b.Balance != 5 {
		t.Fatalf("after: %+v", b)
	}
	// Removed right.
	_, err := w.Pool.Exec(context.Background(), `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1 AND space_id=$2`,
		w.IDs["eva"].Principal.ID, w.Spaces["family"])
	w.Must(err)
	w.Refused("eva", "kids_done", args{"id": k.TaskID}, domain.ErrNotFound)
}

func TestTogether(t *testing.T) {
	w := world(t)
	made := chore(w, args{"title": "Uklidit pokojíček", "icon": "room", "children": []string{"dite", "eva"}, "together": true})
	if len(made) != 1 || len(made[0].Children) != 2 {
		t.Fatalf("%+v", made)
	}
	famtest.Do[kids.Ticked](w, "eva", "kids_done", args{"id": only(w, "dite").TaskID})
	if balance(w, "dite") != 5 || balance(w, "eva") != 5 {
		t.Fatal("both get the points")
	}
	if separate := chore(w, args{"children": []string{"dite", "eva"}}); len(separate) != 2 {
		t.Fatalf("separate duties: %d", len(separate))
	}
}

func TestRewardsNeverBelowZero(t *testing.T) {
	w := world(t)
	ice := famtest.Do[kids.Reward](w, "adam", "kids_reward_save", args{"title": "Zmrzlina", "icon": "icecream", "price": 8})
	film := famtest.Do[kids.Reward](w, "adam", "kids_reward_save", args{"title": "Film", "icon": "movie", "price": 8})
	w.Refused("dite", "kids_reward_request", args{"id": ice.ID}, domain.ErrStateConflict)
	famtest.Do[kids.History](w, "adam", "kids_points_adjust", args{"child": "dite", "delta": 10, "reason": "start"})
	a := famtest.Do[kids.Asked](w, "dite", "kids_reward_request", args{"id": ice.ID})
	b := famtest.Do[kids.Asked](w, "dite", "kids_reward_request", args{"id": film.ID})
	if again := famtest.Do[kids.Asked](w, "dite", "kids_reward_request", args{"id": ice.ID}); again.ID != a.ID {
		t.Fatal("asked twice")
	}
	w.Refused("dite", "kids_reward_decide", args{"id": a.ID, "approve": true}, domain.ErrForbidden)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, x := range []struct{ who, id string }{{"adam", a.ID}, {"bara", b.ID}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = famtest.Try[kids.Asked](w, x.who, "kids_reward_decide", args{"id": x.id, "approve": true})
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) || balance(w, "dite") != 2 {
		t.Fatalf("%v %v %d", errs[0], errs[1], balance(w, "dite"))
	}
	w.Refused("adam", "kids_points_adjust", args{"child": "dite", "delta": -5, "reason": "x"}, domain.ErrStateConflict)
}

func TestSpentPointsAndEnd(t *testing.T) {
	w := world(t)
	made := chore(w, args{"repeat": args{"freq": "daily"}})[0]
	id := only(w, "dite").TaskID
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": id})
	famtest.Do[kids.History](w, "adam", "kids_points_adjust", args{"child": "dite", "delta": -5, "reason": "utraceno"})
	w.Refused("dite", "kids_undo", args{"id": id}, domain.ErrStateConflict)
	got := famtest.Do[kids.Chore](w, "adam", "kids_chore_update", args{"id": made.ID, "version": made.Version, "title": "Hračky"})
	for _, x := range famtest.Do[todo.List](w, "adam", "todo_list", nil).Items {
		if x.Title != "Hračky" {
			t.Fatalf("not renamed: %s", x.Title)
		}
	}
	famtest.Do[kids.Chore](w, "adam", "kids_chore_update", args{"id": made.ID, "version": got.Version, "active": false})
	if l := famtest.Do[todo.List](w, "adam", "todo_list", nil).Items; len(l) != 0 {
		t.Fatalf("%d tasks left", len(l))
	}
}

func TestDevicesAndModule(t *testing.T) {
	w := world(t)
	chore(w, nil)
	id := only(w, "dite").TaskID
	if b := board(w, "panel"); len(b.Children) != 0 {
		t.Fatalf("unpublished: %+v", b)
	}
	w.Refused("panel", "kids_done", args{"id": id}, domain.ErrNotFound)
	w.Publish("panel", domain.ModKids)
	b := board(w, "panel")
	var seen int
	for _, ch := range b.Children {
		if ch.Balance != nil || ch.Rewards != nil {
			t.Fatalf("points on a shared screen: %+v", ch)
		}
		seen += len(ch.Chores)
	}
	if seen != 1 || !strings.Contains(b.Text(), "Uklidit hračky") || b.Chores != nil {
		t.Fatalf("panel: %s", b.Text())
	}
	w.Refused("panel", "kids_points", nil, domain.ErrForbidden)
	_, err := w.Pool.Exec(context.Background(), `UPDATE settings SET value=jsonb_set(value,'{kids}','false') WHERE key='modules'`)
	w.Must(err)
	w.Runner = ops.NewRunner(w.Runner.Env, catalog)
	w.Refused("dite", "kids_board", nil, domain.ErrForbidden)
	// The task stays a task; its points are not lost for when the module is back.
	famtest.Do[any](w, "dite", "todo_complete", args{"id": id})
	if count(w, `SELECT count(*) FROM kids_points`) != 1 {
		t.Fatal("not counted")
	}
}

// A link from a common task tells a child nothing of a sibling's own chore.
func TestLinkHidesTheChoreOfASibling(t *testing.T) {
	w := world(t)
	own := chore(w, args{"children": []string{"eva"}})[0]
	task := famtest.Do[todo.Todo](w, "adam", "todo_create", args{"title": "Připravit dárek", "space": "family", "about": own.ID})
	for who, want := range map[string]int{"adam": 1, "eva": 1, "dite": 0} {
		var linked []core.Object
		w.Must(w.Runner.Reading(context.Background(), w.IDs[who], func(c *ops.Call) (err error) {
			linked, err = core.Linked(context.Background(), c, task.ID, "about")
			return err
		}))
		if len(linked) != want {
			t.Errorf("%s: linked %+v", who, linked)
		}
		// The chore has a task of its own about it, besides the common one.
		if items := famtest.Do[todo.List](w, who, "todo_list", args{"about": own.ID}).Items; len(items) != 2*want {
			t.Errorf("%s: about %+v", who, items)
		}
	}
}
