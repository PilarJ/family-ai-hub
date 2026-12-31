package kids_test

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/famtest"
	"familyhub/internal/kids"
)

type found struct {
	Items []domain.SearchHit `json:"items"`
}

func TestDevicesAndSiblingsSeeOnlyTheirs(t *testing.T) {
	w := world(t)
	if b := board(w, "panel"); len(b.Children) != 0 {
		t.Fatalf("unpublished panel: %+v", b)
	}
	chore(w, args{"title": "Zalít kytky"})
	theirs := chore(w, args{"title": "Ustlat postel", "children": []string{"eva"}})[0]
	chore(w, args{"title": "Uklidit pokojíček", "children": []string{"dite", "eva"}, "together": true})
	w.Publish("panel", domain.ModKids)
	w.Publish("hlas", domain.ModKids)
	for _, x := range []struct {
		who, query string
		want       int
	}{{"dite", "ustlat postel", 0}, {"eva", "ustlat postel", 1}, {"dite", "zalít kytky", 1}, {"dite", "uklidit pokojíček", 1},
		{"eva", "uklidit pokojíček", 1}, {"adam", "ustlat postel", 1}} {
		var chores int
		for _, h := range famtest.Do[found](w, x.who, "record_find", args{"query": x.query}).Items {
			if h.Kind == kids.KindChore {
				chores++
			}
		}
		if chores != x.want {
			t.Errorf("%s finds %q: %d", x.who, x.query, chores)
		}
	}
	w.Refused("dite", "record_history", args{"id": theirs.ID}, domain.ErrNotFound)
}

// A panel lists a child only for what is published.
func TestPanelNamesOnlyPublishedChildren(t *testing.T) {
	w := world(t)
	chore(w, nil)
	w.Publish("panel", domain.ModKids)
	if b := board(w, "panel"); len(b.Children) != 1 || b.Children[0].Name != "dite" {
		t.Fatalf("panel: %+v", b.Children)
	}
}

func TestStaleApprovalRefused(t *testing.T) {
	w := world(t)
	chore(w, args{"approval": true})
	id := only(w, "dite").TaskID
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": id})
	seen := board(w, "adam").Waiting[0].Round
	famtest.Do[kids.Ticked](w, "dite", "kids_undo", args{"id": id})
	famtest.Do[kids.Ticked](w, "dite", "kids_done", args{"id": id})
	w.Refused("adam", "kids_approve", args{"id": id, "approve": true, "round": seen}, domain.ErrStateConflict)
	w.Refused("adam", "kids_approve", args{"id": id, "approve": false, "round": seen}, domain.ErrStateConflict)
	if balance(w, "dite") != 0 {
		t.Fatal("credited by an old page")
	}
	famtest.Do[kids.Ticked](w, "adam", "kids_approve", args{"id": id, "approve": true, "round": board(w, "adam").Waiting[0].Round})
}

// Ending a chore takes the series and the waiting task before the chore itself,
// the order a completion holds them in; otherwise the two deadlock.
func TestEndingLocksTaskBeforeChore(t *testing.T) {
	for name, more := range map[string]args{"once": nil, "repeating": {"repeat": args{"freq": "daily"}}} {
		t.Run(name, func(t *testing.T) {
			w := world(t)
			made := chore(w, more)[0]
			held := only(w, "dite").TaskID
			if more != nil {
				w.Must(w.Pool.QueryRow(context.Background(), `SELECT series_id::text FROM todos WHERE object_id=$1`, held).Scan(&held))
			}
			ctx := context.Background()
			tx, err := w.Pool.Begin(ctx)
			w.Must(err)
			defer func() { _ = tx.Rollback(ctx) }()
			_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR UPDATE`, held)
			w.Must(err)
			ended := make(chan error, 1)
			go func() {
				_, err := famtest.Try[kids.Chore](w, "adam", "kids_chore_update", args{"id": made.ID, "version": made.Version, "active": false})
				ended <- err
			}()
			for i := 0; count(w, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 0; i++ {
				if i > 500 {
					t.Fatal("the update does not wait")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// What the completion still needs: the key of the chore.
			_, err = tx.Exec(ctx, `SELECT 1 FROM objects WHERE id=$1 FOR KEY SHARE NOWAIT`, made.ID)
			if err != nil {
				t.Errorf("the chore is held while waiting for the task: %v", err)
			}
			w.Must(tx.Rollback(ctx))
			w.Must(<-ended)
		})
	}
}

// F9/G7: an ID a device kept does not finish a task that was made sensitive
// meanwhile, neither with the rights of the chore's author.
func TestDeviceCannotFinishATaskMadeSensitive(t *testing.T) {
	for _, who := range []string{"panel", "hlas"} {
		t.Run(who, func(t *testing.T) {
			w := world(t)
			w.Publish(who, domain.ModKids)
			chore(w, nil)
			id := only(w, "dite").TaskID
			famtest.Do[any](w, "adam", "todo_update", args{"id": id, "version": 1, "quiet": true})
			w.Refused(who, "kids_done", args{"id": id}, domain.ErrNotFound)
			if balance(w, "dite") != 0 || count(w, `SELECT count(*) FROM todos WHERE status='done'`) != 0 {
				t.Error("finished through a kept ID")
			}
		})
	}
}
