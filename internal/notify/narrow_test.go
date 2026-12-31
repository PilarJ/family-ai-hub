package notify_test

// K7 of the ninth review: a change that takes a record from somebody is not
// confirmed while a message is on its way.

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/famtest"
	"familyhub/internal/modules"
)

// onItsWay holds one message after the last look at what it says; call release
// to let it go.
func onItsWay(t *testing.T) (w *famtest.World, release func()) {
	t.Helper()
	w, p, worker, _ := attempt(t, modules.Catalog)
	d := claim(w, worker)
	entered, gate, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	p.first = func() error { close(entered); <-gate; return nil }
	go func() {
		defer close(done)
		w.Must(worker.Send(context.Background(), d))
	}()
	select {
	case <-entered:
	case <-time.After(20 * time.Second):
		t.Fatal("nothing sent")
	}
	open := false
	release = func() {
		if !open {
			open = true
			close(gate)
			<-done
		}
	}
	t.Cleanup(release)
	return w, release
}

// start runs a change and tells whether it is over, or waits for a lock.
func start(t *testing.T, w *famtest.World, change func() error) (waits bool, done <-chan error) {
	t.Helper()
	out := make(chan error, 1)
	go func() { out <- change() }()
	for range 1000 {
		select {
		case err := <-out:
			out <- err
			return false, out
		default:
		}
		var n int
		w.Must(w.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n))
		if n > 0 {
			return true, out
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("neither over nor waiting")
	return false, nil
}

func TestNarrowingWaitsForTheMessage(t *testing.T) {
	type made struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	for name, c := range map[string]struct {
		create  string
		with    famtest.Args
		change  string
		to      famtest.Args
		narrows bool
	}{
		"sensitive task":     {create: "todo_create", with: famtest.Args{"title": "Zubař", "space": "family"}, change: "todo_update", to: famtest.Args{"quiet": true}, narrows: true},
		"sensitive series":   {create: "todo_create", with: famtest.Args{"title": "Zubař", "space": "family", "due": "2027-01-05", "repeat": famtest.Args{"freq": "weekly"}}, change: "todo_update", to: famtest.Args{"quiet": true, "scope": "all"}, narrows: true},
		"sensitive pet":      {create: "pet_create", with: famtest.Args{"name": "Rex", "species": "dog"}, change: "pet_update", to: famtest.Args{"quiet": true}, narrows: true},
		"sensitive calendar": {create: "calendar_create", with: famtest.Args{"name": "Rodina"}, change: "calendar_update", to: famtest.Args{"quiet": true}, narrows: true},
		"moved moment":       {create: "moment_create", with: famtest.Args{"title": "Výlet", "space": "family"}, change: "moment_update", to: famtest.Args{"space": "private"}, narrows: true},
		"deleted moment":     {create: "moment_create", with: famtest.Args{"title": "Výlet", "space": "family"}, change: "moment_delete", to: famtest.Args{}, narrows: true},
		"renamed task":       {create: "todo_create", with: famtest.Args{"title": "Zubař", "space": "family"}, change: "todo_update", to: famtest.Args{"title": "Lékař", "quiet": false}},
		"renamed moment":     {create: "moment_create", with: famtest.Args{"title": "Výlet", "space": "family"}, change: "moment_update", to: famtest.Args{"title": "Hory", "quiet": false}},
	} {
		t.Run(name, func(t *testing.T) {
			w, release := onItsWay(t)
			o := famtest.Do[made](w, "adam", c.create, c.with)
			args := famtest.Args{"id": o.ID, "version": o.Version}
			for k, v := range c.to {
				args[k] = v
			}
			waits, done := start(t, w, func() error {
				_, err := famtest.Try[any](w, "adam", c.change, args)
				return err
			})
			if waits != c.narrows {
				t.Errorf("waits: %v", waits)
			}
			release()
			w.Must(<-done)
		})
	}
}
