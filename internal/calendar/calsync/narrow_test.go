package calsync

// K7 of the ninth review outside the operations: what comes from over there may
// delete events: a person who chooses it waits for the messages on their way, a
// run in the background is put off.

import (
	"net/http/httptest"
	"testing"

	"familyhub/internal/db"

	"github.com/jackc/pgx/v5"
)

func TestDeletionFromOverThereWaitsForTheMessage(t *testing.T) {
	dav := newDAV()
	for _, name := range []string{"a", "b", "c"} {
		dav.put(name+".ics", single2027(name+"@x", "Akce "+name, "20270110"))
	}
	server := httptest.NewServer(dav)
	defer server.Close()
	h := connect(t, NewAccount{Provider: CalDAV, URL: server.URL, User: "u", Password: "heslo", AllowPrivate: true})
	h.sync()
	h.Must(h.s.SetWrite(ctx, h.IDs["adam"], h.binding, true))
	for _, name := range []string{"b", "c"} {
		h.rename("Akce "+name, "Hub "+name)
		dav.put(name+".ics", single2027(name+"@x", "Jinde "+name, "20270110"))
	}
	h.sync()
	conflicts, err := h.s.Conflicts(ctx, h.IDs["adam"])
	h.Must(err)
	if len(conflicts) != 2 {
		t.Fatalf("conflicts: %+v", conflicts)
	}
	// onItsWay holds what a message on its way holds.
	onItsWay := func() pgx.Tx {
		tx, err := h.Pool.Begin(ctx)
		h.Must(err)
		t.Cleanup(func() { _ = tx.Rollback(ctx) })
		if held, err := db.TryHoldSending(ctx, tx); err != nil || !held {
			t.Fatal(held, err)
		}
		return tx
	}
	sending := onItsWay()
	h.sync() // nothing changed there: no waiting
	h.Must(h.s.Resolve(ctx, h.IDs["adam"], conflicts[0].ID, true, conflicts[0].Seen))
	waits := func(name string, change func() error) {
		done := make(chan struct{})
		var failed error
		go func() { failed = change(); close(done) }()
		t.Log(name)
		h.waits(done)
		h.Must(sending.Rollback(ctx))
		wait(t, done, name)
		h.Must(failed)
	}
	waits("their version", func() error {
		return h.s.Resolve(ctx, h.IDs["adam"], conflicts[1].ID, false, conflicts[1].Seen)
	})
	// A run that may delete is put off, it does not wait.
	sending = onItsWay()
	dav.remove("a.ics")
	there := func() int { return len(h.events("2027-01-10", 1)) }
	_ = h.s.Sync(ctx, h.binding)
	if n := there(); n != 3 {
		t.Fatalf("%d events while a message is on its way", n)
	}
	h.Must(sending.Rollback(ctx))
	h.sync()
	if n := there(); n != 2 {
		t.Errorf("%d events", n)
	}
}
