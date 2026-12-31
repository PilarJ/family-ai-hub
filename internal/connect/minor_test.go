package connect

import (
	"context"
	"testing"
	"time"

	"familyhub/internal/db"
	"familyhub/internal/domain"
	"familyhub/internal/identity"
)

// queued waits until n requests stand in line for an advisory lock.
func (w *world) queued(n int) {
	w.t.Helper()
	for got, deadline := 0, time.Now().Add(3*time.Second); got < n && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&got))
	}
}

// Two withdrawals of the same waiting order, both held back by somebody who is
// confirming: neither may be lost to a deadlock.
func TestWithdrawalsQueuedTogetherAllSucceed(t *testing.T) {
	type run struct {
		w      *world
		people *identity.Service
		server string
		tools  map[string]string
		ai     string // the connection that asked
	}
	grant := func(r run) error { return r.w.s.SetGrant(ctx, r.w.web("adam"), r.tools["order"], "eva", false) }
	off := func(r run) error { return r.w.s.SetServerEnabled(ctx, r.w.web("adam"), r.server, false) }
	block := func(r run) error { return r.w.s.Block(ctx, r.w.web("adam"), r.tools["order"]) }
	remove := func(r run) error { return r.w.s.RemoveServer(ctx, r.w.web("adam"), r.server) }
	disable := func(r run) error { return r.people.SetPrincipalStatus(ctx, r.w.web("adam"), "eva", "disabled") }
	revoke := func(r run) error { return r.people.RevokeConnection(ctx, r.w.web("eva"), r.ai) }
	logout := func(r run) error { return r.people.Logout(ctx, "session-of-the-test") }
	cancelAll := func(r run) error { return r.w.s.CancelWaiting(ctx, r.w.web("adam")) }
	for name, pair := range map[string][2]func(run) error{
		"grant, remove":   {grant, remove},
		"disable, remove": {off, remove},
		"block, remove":   {block, remove},
		"member, remove":  {disable, remove},
		"revoke, remove":  {revoke, remove},
		"logout, remove":  {logout, remove},
		"remove, member":  {remove, disable},
		"off, member":     {cancelAll, disable},
		"off, remove":     {cancelAll, remove},
	} {
		t.Run(name, func(t *testing.T) {
			w, _, server, tools := orderShop(t)
			web, ai := w.web("eva"), w.ai("eva")
			c := w.waiting(ai, web, "shop__order", `{}`)
			// The session that signs out asked for an order too.
			session := w.web("eva")
			_, err := w.pool.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind,expires_at) VALUES($1,$2,'access',now()+interval '1 hour')`,
				identity.HashToken("session-of-the-test"), session.ConnectionID)
			w.must(err)
			_, err = w.pool.Exec(ctx, `UPDATE mcp_confirmations SET connection_id=$2 WHERE id=$1 AND $3`, c.ID, session.ConnectionID,
				name == "logout, remove")
			w.must(err)
			r := run{w, identity.New(w.pool), server, tools, ai.ConnectionID}

			hold, err := w.pool.Begin(ctx)
			w.must(err)
			defer func() { _ = hold.Rollback(ctx) }()
			w.must(holdPermissions(ctx, hold))
			errs := make(chan error, 2)
			for i, withdraw := range pair {
				go func() { errs <- withdraw(r) }()
				w.queued(i + 1)
			}
			w.must(hold.Commit(ctx))
			for range pair {
				select {
				case err := <-errs:
					if err != nil {
						t.Error(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("stuck")
				}
			}
			var waiting int
			w.must(w.pool.QueryRow(context.Background(), `SELECT count(*) FROM mcp_confirmations WHERE state='waiting'`).Scan(&waiting))
			if waiting != 0 {
				t.Error("still waiting", waiting)
			}
		})
	}
}

func TestRemovingOrReplacingAnAccountCancelsItsOrder(t *testing.T) {
	w, sh := newWorld(t), newShop(t)
	id := w.server("shop", sh.URL, "bearer", "member")
	web, ai := w.web("eva"), w.ai("eva")
	owner := w.web("adam")
	w.must(w.s.SetSecret(ctx, owner, id, "owners-token"))
	ids := w.approve(id, map[string]string{"order": ClassOrder})
	w.grant(ids["order"], "eva")
	w.must(w.s.SetSecret(ctx, web, id, "first"))
	c := w.waiting(ai, web, "shop__order", `{}`)
	w.must(w.s.SetSecret(ctx, web, id, "second"))
	if got := w.state(c.ID); got != "canceled" {
		t.Error("replaced", got)
	}
	c = w.waiting(ai, web, "shop__order", `{}`)
	w.must(w.s.Disconnect(ctx, web, id))
	if got := w.state(c.ID); got != "canceled" {
		t.Error("removed", got)
	}
}

// Cancelled orders, however many, do not hide what may have gone through.
func TestCancelledOrdersDoNotPushExecutedOnesOff(t *testing.T) {
	w := newWorld(t)
	web := w.web("eva")
	add := func(state string, age, n int) {
		_, err := w.pool.Exec(ctx, `INSERT INTO mcp_confirmations(principal_id,tool,server_name,arguments,args_hash,fingerprint,state,
			created_at,expires_at) SELECT $1,$2,'x','{}','h','f',$2,now()-make_interval(mins => $3),now() FROM generate_series(1,$4)`,
			w.people["eva"].ID, state, age, n)
		w.must(err)
	}
	for _, state := range []string{"done", "unknown", "failed"} {
		add(state, 600, 1)
	}
	for _, state := range []string{"canceled", "expired", "rejected"} {
		add(state, 1, 100)
	}
	list, err := w.s.Confirmations(ctx, web)
	w.must(err)
	seen := map[string]int{}
	for _, c := range list {
		seen[c.State]++
	}
	if len(list) != 100 || seen["done"] != 1 || seen["unknown"] != 1 || seen["failed"] != 1 {
		t.Error(len(list), seen)
	}
}

// A token that could not be revoked is not forgotten in silence.
func TestAFailedRevocationIsTold(t *testing.T) {
	w, a := newWorld(t), newAuthShop(t)
	id := w.server("shop", a.front.URL+"/mcp", "oauth", "member")
	web, owner := w.web("eva"), w.web("adam")
	w.link(a, owner, id, "adam")
	ids := w.approve(id, map[string]string{"cart": ClassRead})
	w.grant(ids["cart"], "eva")
	w.link(a, web, id, "eva")
	w.must(w.s.Disconnect(ctx, web, id))
	s := w.withKey(otherKey, "") // the queued tokens can no longer be opened
	for range revokeAttempts {
		list, err := s.Unrevoked(ctx, owner)
		w.must(err)
		if len(list) != 0 {
			t.Error("told too early", list)
		}
		w.must(s.Sweep(ctx))
	}
	for name, want := range map[string]int{"adam": 1, "eva": 1, "baruska": 0} {
		list, err := s.Unrevoked(ctx, w.web(name))
		w.must(err)
		if len(list) != want || want == 1 && (list[0].Server != "Obchod shop" || list[0].Member != "eva") {
			t.Error(name, list)
		}
	}
	// Given up on: the notice stays, the token does not.
	var failed, kept int
	w.must(w.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE length(sealed)>0)
		FROM mcp_revocations WHERE failed`).Scan(&failed, &kept))
	if failed != 2 && failed != 1 || kept != 0 {
		t.Error("failed", failed, "still holding a token", kept)
	}
	if _, err := s.Unrevoked(ctx, w.ai("eva")); err == nil {
		t.Error("an AI reads it")
	}
	// The name stays when the server goes, and the notice for a month.
	w.must(s.RemoveServer(ctx, owner, id))
	list, err := s.Unrevoked(ctx, web)
	if err != nil || len(list) != 1 || list[0].Server != "Obchod shop" {
		t.Error(list, err)
	}
	_, err = w.pool.Exec(ctx, `UPDATE mcp_revocations SET created_at=now()-interval '31 days'`)
	w.must(err)
	w.must(s.Sweep(ctx))
	if list, err = s.Unrevoked(ctx, owner); err != nil || len(list) != 0 {
		t.Error(list, err)
	}
}

// A statement that stands alone must wait for the lock before it takes a row,
// or it deadlocks with a transaction that holds the lock and wants the row.
func TestASingleStatementTakesNoRowBeforeTheLock(t *testing.T) {
	w, sh := newWorld(t), newShop(t)
	id := w.server("shop", sh.URL, "bearer", "household")
	owner, session := w.web("adam"), w.web("eva")
	w.must(w.s.SetSecret(ctx, owner, id, "token"))
	ids := w.approve(id, map[string]string{"order": ClassOrder})
	w.grant(ids["order"], "eva")
	_, err := w.pool.Exec(ctx, `INSERT INTO tokens(token_hash,connection_id,kind,expires_at) VALUES($1,$2,'access',now()+interval '1 hour')`,
		identity.HashToken("session-of-the-test"), session.ConnectionID)
	w.must(err)
	for _, x := range []struct {
		table    string
		withdraw func() error
	}{
		{"mcp_grants", func() error { return w.s.SetGrant(ctx, owner, ids["order"], "eva", false) }},
		{"mcp_tools", func() error { return w.s.Block(ctx, owner, ids["order"]) }},
		{"mcp_accounts", func() error { return w.s.Disconnect(ctx, owner, id) }},
		{"mcp_servers", func() error { return w.s.SetServerEnabled(ctx, owner, id, false) }},
		{"connections", func() error { return identity.New(w.pool).Logout(ctx, "session-of-the-test") }},
		// No trigger covers a membership: only the change of accounts itself
		// takes the lock, so it has to be seen waiting.
		{"memberships", func() error { return identity.New(w.pool).Grant(ctx, owner, "baruska", "family", domain.RoleMember) }},
	} {
		t.Run(x.table, func(t *testing.T) {
			hold, err := w.pool.Begin(ctx)
			w.must(err)
			defer func() { _ = hold.Rollback(ctx) }()
			w.must(db.LockWithdrawals(ctx, hold))
			done := make(chan error, 1)
			go func() { done <- x.withdraw() }()
			w.queued(1)
			if _, err := hold.Exec(ctx, `SELECT 1 FROM `+x.table+` FOR UPDATE NOWAIT`); err != nil {
				t.Error("a row is taken while waiting:", err)
			}
			select {
			case err := <-done:
				t.Error("did not wait:", err)
				done <- err
			default:
			}
			w.must(hold.Rollback(ctx))
			if err := <-done; err != nil {
				t.Error(err)
			}
		})
	}
}
