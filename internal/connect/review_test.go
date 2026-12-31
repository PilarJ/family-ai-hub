package connect

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"familyhub/internal/apps"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/gateway/oauth"
	"familyhub/internal/identity"
)

// duringRefresh runs hook while a token is being renewed: the time in which a
// right can be withdrawn between the check and the call.
type duringRefresh struct {
	Gateway
	hook func()
}

func (d duringRefresh) Refresh(context.Context, gwapi.RefreshRequest) (*oauth.Token, error) {
	d.hook()
	return &oauth.Token{AccessToken: "new-access-token", ExpiresIn: 3600}, nil
}

// signedIn stores an OAuth account of the household, as a finished link would.
func (w *world) signedIn(serverID string) {
	w.t.Helper()
	server, err := w.s.server(ctx, serverID)
	w.must(err)
	later := time.Now().Add(time.Hour)
	w.must(w.s.store(ctx, server, nil, secret{Access: "old-access-token", Refresh: "r", Client: &oauth.ClientInfo{ClientID: "c"}}, &later))
}

func (w *world) state(id string) string {
	w.t.Helper()
	var state string
	w.must(w.pool.QueryRow(ctx, `SELECT state FROM mcp_confirmations WHERE id=$1`, id).Scan(&state))
	return state
}

func (w *world) waiting(ai, web *domain.Identity, tool, args string) *Confirmation {
	w.t.Helper()
	a, err := w.call(ai, tool, args)
	w.must(err)
	c, err := w.s.Confirmation(ctx, web, a.Confirmation.ID)
	w.must(err)
	return c
}

// orderShop is a shop without sign-in where eva may order and add.
func orderShop(t *testing.T) (*world, *shop, string, map[string]string) {
	t.Helper()
	w, sh := newWorld(t), newShop(t)
	id := w.server("shop", sh.URL, "none", "household")
	ids := w.approve(id, map[string]string{"order": ClassOrder, "add": ClassChange})
	w.grant(ids["order"], "eva")
	w.grant(ids["add"], "eva")
	return w, sh, id, ids
}

func TestNothingIsSentAfterAWithdrawalDuringRenewal(t *testing.T) {
	for _, mode := range []string{"order-grant", "order-block", "order-disable", "order-revoke", "call-grant", "call-disable",
		"call-revoke", "request-grant"} {
		t.Run(mode, func(t *testing.T) {
			w, sh := newWorld(t), newShop(t)
			id := w.server("shop", sh.URL, "oauth", "household")
			w.signedIn(id)
			ids := w.approve(id, map[string]string{"order": ClassOrder, "add": ClassChange})
			w.grant(ids["order"], "eva")
			w.grant(ids["add"], "eva")
			web, ai := w.web("eva"), w.ai("eva")
			var c *Confirmation
			if strings.HasPrefix(mode, "order") {
				c = w.waiting(ai, web, "shop__order", `{}`)
			}
			_, err := w.pool.Exec(ctx, `UPDATE mcp_accounts SET expires_at=now()`)
			w.must(err)
			owner := w.web("adam")
			kind, what, _ := strings.Cut(mode, "-")
			tool := ids["order"]
			if kind == "call" {
				tool = ids["add"]
			}
			w.use(duringRefresh{w.gw, func() {
				switch what {
				case "block":
					w.must(w.s.Block(ctx, owner, tool))
				case "disable":
					w.must(w.s.SetServerEnabled(ctx, owner, id, false))
				case "revoke":
					_, err := w.pool.Exec(ctx, `UPDATE connections SET revoked_at=now() WHERE id=$1`, ai.ConnectionID)
					w.must(err)
				default:
					w.must(w.s.SetGrant(ctx, owner, tool, "eva", false))
				}
			}})
			switch kind {
			case "call":
				_, err = w.call(ai, "shop__add", `{}`)
			case "request":
				_, err = w.call(ai, "shop__order", `{}`)
				var n int
				w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_confirmations`).Scan(&n))
				if n != 0 {
					t.Error("a confirmation was made after the withdrawal")
				}
			default:
				_, err = w.s.Confirm(ctx, web, c.ID, c.Hash, false)
			}
			if err == nil || len(sh.seen()) != 0 {
				t.Errorf("after withdrawal: err=%v sent=%v", err, sh.seen())
			}
		})
	}
}

func TestWithdrawalCancelsWaitingOrdersForGood(t *testing.T) {
	type env struct {
		w      *world
		server string
		tool   string
		ai     *domain.Identity
	}
	sql := func(e env, q string, args ...any) {
		_, err := e.w.pool.Exec(ctx, q, args...)
		e.w.must(err)
	}
	cases := map[string]struct{ withdraw, restore func(env) }{
		"grant removed": {
			func(e env) { e.w.must(e.w.s.SetGrant(ctx, e.w.web("adam"), e.tool, "eva", false)) },
			func(e env) { e.w.grant(e.tool, "eva") },
		},
		"tool blocked": {
			func(e env) { e.w.must(e.w.s.Block(ctx, e.w.web("adam"), e.tool)) },
			func(e env) { sql(e, `UPDATE mcp_tools SET state='allowed' WHERE id=$1`, e.tool) },
		},
		"tool reclassified": {
			func(e env) { sql(e, `UPDATE mcp_tools SET class='change' WHERE id=$1`, e.tool) },
			func(e env) { sql(e, `UPDATE mcp_tools SET class='order' WHERE id=$1`, e.tool) },
		},
		"tool changed": {
			func(e env) { sql(e, `UPDATE mcp_tools SET fingerprint='other' WHERE id=$1`, e.tool) },
			func(e env) { sql(e, `UPDATE mcp_tools SET fingerprint=approved_fingerprint WHERE id=$1`, e.tool) },
		},
		"tool gone": {
			func(e env) { sql(e, `UPDATE mcp_tools SET present=false WHERE id=$1`, e.tool) },
			func(e env) { sql(e, `UPDATE mcp_tools SET present=true WHERE id=$1`, e.tool) },
		},
		"server disabled": {
			func(e env) { e.w.must(e.w.s.SetServerEnabled(ctx, e.w.web("adam"), e.server, false)) },
			func(e env) { e.w.must(e.w.s.SetServerEnabled(ctx, e.w.web("adam"), e.server, true)) },
		},
		"server hidden": {
			func(e env) {
				e.w.must(e.w.s.SetOffered(ctx, e.w.web("eva"), e.ai.ConnectionID, e.server, false))
			},
			func(e env) {
				e.w.must(e.w.s.SetOffered(ctx, e.w.web("eva"), e.ai.ConnectionID, e.server, true))
			},
		},
		"connection revoked": {
			func(e env) { sql(e, `UPDATE connections SET revoked_at=now() WHERE id=$1`, e.ai.ConnectionID) },
			func(e env) { sql(e, `UPDATE connections SET revoked_at=NULL WHERE id=$1`, e.ai.ConnectionID) },
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w, sh, server, ids := orderShop(t)
			e := env{w, server, ids["order"], w.ai("eva")}
			web := w.web("eva")
			c := w.waiting(e.ai, web, "shop__order", `{}`)
			change.withdraw(e)
			if got := w.state(c.ID); got != "canceled" {
				t.Fatal("still", got)
			}
			change.restore(e)
			if _, err := w.s.Confirm(ctx, web, c.ID, c.Hash, false); err == nil || len(sh.seen()) != 0 || w.state(c.ID) != "canceled" {
				t.Error("revived", err, sh.seen())
			}
		})
	}
}

// The checks at confirmation time stand on their own, whatever the database
// cancels by itself.
func TestConfirmChecksWithoutTriggers(t *testing.T) {
	for name, q := range map[string]string{
		"revoked connection": `UPDATE connections SET revoked_at=now() WHERE kind='pat'`,
		"class":              `UPDATE mcp_tools SET class='change' WHERE name='order'`,
		"fingerprint":        `UPDATE mcp_tools SET fingerprint='other', approved_fingerprint='other' WHERE name='order'`,
	} {
		t.Run(name, func(t *testing.T) {
			w, sh, _, _ := orderShop(t)
			web := w.web("eva")
			c := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
			for _, table := range []string{"connections", "mcp_tools"} {
				_, err := w.pool.Exec(ctx, `ALTER TABLE `+table+` DISABLE TRIGGER USER`)
				w.must(err)
			}
			_, err := w.pool.Exec(ctx, q)
			w.must(err)
			if _, err := w.s.Confirm(ctx, web, c.ID, c.Hash, false); err == nil || len(sh.seen()) != 0 {
				t.Error("sent", err, sh.seen())
			}
		})
	}
}

// Both confirmations pass every early check before either may write.
func TestConcurrentConfirmationsSendOnce(t *testing.T) {
	w, sh, _, _ := orderShop(t)
	web := w.web("eva")
	c := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	hold, err := w.pool.Begin(ctx)
	w.must(err)
	defer func() { _ = hold.Rollback(ctx) }()
	_, err = hold.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('mcp-withdraw',0))`)
	w.must(err)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.s.Confirm(ctx, web, c.ID, c.Hash, false)
			errs <- err
		}()
	}
	for n, deadline := 0, time.Now().Add(10*time.Second); n < 2; time.Sleep(10 * time.Millisecond) {
		w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&n))
		if time.Now().After(deadline) {
			t.Fatal("confirmations do not wait for a withdrawal")
		}
	}
	w.must(hold.Rollback(ctx))
	wg.Wait()
	first, second := <-errs, <-errs
	if (first == nil) == (second == nil) || len(sh.seen()) != 1 {
		t.Error(first, second, sh.seen())
	}
}

// answer replaces what the gateway says to a call.
type answer struct {
	Gateway
	err error
}

func (a answer) Call(context.Context, gwapi.CallRequest) (*gwapi.CallResponse, error) {
	return nil, a.err
}

func TestALostAnswerIsUnknown(t *testing.T) {
	for name, lost := range map[string]error{
		"gateway says unknown": &gwapi.Error{Code: gwapi.CodeTimeout, Outcome: gwapi.OutcomeUnknown},
		"no answer at all":     errors.New("connection reset"),
	} {
		t.Run(name, func(t *testing.T) {
			w, _, _, _ := orderShop(t)
			web := w.web("eva")
			c := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
			w.use(answer{w.gw, lost})
			done, err := w.s.Confirm(ctx, web, c.ID, c.Hash, false)
			w.must(err)
			if done.State != "unknown" {
				t.Error(done.State)
			}
		})
	}
}

func TestARepeatedOrderNeedsASecondYes(t *testing.T) {
	for state, lost := range map[string]error{"unknown": errors.New("connection reset"), "done": nil, "executing": nil} {
		t.Run(state, func(t *testing.T) {
			w, sh, _, _ := orderShop(t)
			web, ai := w.web("eva"), w.ai("eva")
			first := w.waiting(ai, web, "shop__order", `{"n":1}`)
			if first.Earlier != nil {
				t.Fatal("nothing went before", first.Earlier)
			}
			if lost != nil {
				w.use(answer{w.gw, lost})
			}
			_, err := w.s.Confirm(ctx, web, first.ID, first.Hash, false)
			w.must(err)
			w.use(w.gw)
			if state == "executing" {
				_, err = w.pool.Exec(ctx, `UPDATE mcp_confirmations SET state='executing'`)
				w.must(err)
			}
			other := w.waiting(ai, web, "shop__order", `{"n":2}`)
			if other.Earlier != nil {
				t.Error("another order", other.Earlier)
			}
			again := w.waiting(ai, web, "shop__order", `{"n":1}`)
			if again.Earlier == nil || again.Earlier.State != state || again.Earlier.At.IsZero() ||
				state == "done" && !strings.Contains(again.Earlier.Result, "data of") {
				t.Fatalf("%+v", again.Earlier)
			}
			before := len(sh.seen())
			_, err = w.s.Confirm(ctx, web, again.ID, again.Hash, false)
			wantCode(t, err, "order_repeated")
			if len(sh.seen()) != before || w.state(again.ID) != "waiting" {
				t.Fatal("sent without the second yes")
			}
			done, err := w.s.Confirm(ctx, web, again.ID, again.Hash, true)
			w.must(err)
			if done.State != "done" || len(sh.seen()) != before+1 {
				t.Error(done.State, sh.seen())
			}
			// A day later nobody is asked twice.
			_, err = w.pool.Exec(ctx, `UPDATE mcp_confirmations SET decided_at=now()-interval '25 hours' WHERE decided_at IS NOT NULL`)
			w.must(err)
			if late := w.waiting(ai, web, "shop__order", `{"n":1}`); late.Earlier != nil {
				t.Error(late.Earlier)
			}
		})
	}
}

func TestWaitingOrdersAreBounded(t *testing.T) {
	w, _, _, _ := orderShop(t)
	web, ai := w.web("eva"), w.ai("eva")
	// Twenty different tools, so that no order replaces another.
	for i := range maxWaiting {
		_, err := w.pool.Exec(ctx, `INSERT INTO mcp_confirmations(principal_id,tool,server_name,arguments,args_hash,fingerprint,expires_at)
			VALUES($1,$2,'x','{}','h','f',now()+interval '10 minutes')`, w.people["eva"].ID, fmt.Sprint("t", i))
		w.must(err)
	}
	_, err := w.call(ai, "shop__order", `{}`)
	wantCode(t, err, "state_conflict")
	if !strings.Contains(domain.AsError(err).Message, "20") {
		t.Error(err)
	}
	n, err := w.s.Undecided(ctx, web)
	if err != nil || n != maxWaiting {
		t.Error(n, err)
	}
	if n, err = w.s.Undecided(ctx, w.web("adam")); err != nil || n != 0 {
		t.Error("an adult's orders are not the owner's to decide", n, err)
	}

	_, err = w.pool.Exec(ctx, `DELETE FROM mcp_confirmations`)
	w.must(err)
	big := `{"s":"` + strings.Repeat("a", 32<<10) + `"}`
	_, err = w.call(ai, "shop__order", big)
	wantCode(t, err, "invalid_request")
	// Only what a person has to read is so small.
	_, err = w.call(ai, "shop__add", big)
	w.must(err)
}

func TestAWaitingOrderBelongsToItsConnection(t *testing.T) {
	w, _, _, _ := orderShop(t)
	web := w.web("eva")
	first := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	second := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	if first.ID == second.ID || w.state(first.ID) != "canceled" {
		t.Error("one connection got the confirmation of another", first.ID, second.ID)
	}
}

// changed makes the gateway see another definition than the approved one.
var changed = &gwapi.Error{Code: gwapi.CodeToolChanged, Outcome: gwapi.OutcomeNotSent}

func TestAMembersListingDoesNotDisableTheTool(t *testing.T) {
	for _, mode := range []string{"member", "household"} {
		t.Run(mode, func(t *testing.T) {
			w, sh := newWorld(t), newShop(t)
			id := w.server("shop", sh.URL, "bearer", mode)
			w.must(w.s.SetSecret(ctx, w.web("adam"), id, "token-adam"))
			ids := w.approve(id, map[string]string{"add": ClassChange})
			w.grant(ids["add"], "eva")
			w.grant(ids["add"], "adam")
			if mode == "member" {
				w.must(w.s.SetSecret(ctx, w.web("eva"), id, "token-eva"))
			}
			state := func() (s string) {
				w.must(w.pool.QueryRow(ctx, `SELECT state FROM mcp_tools WHERE id=$1`, ids["add"]).Scan(&s))
				return s
			}
			w.use(answer{w.gw, changed})
			_, err := w.call(w.ai("eva"), "shop__add", `{}`)
			if mode == "household" {
				// The owner approved from this account: everybody waits.
				wantCode(t, err, ErrToolChanged.Code)
				if state() != "pending" {
					t.Error(state())
				}
				return
			}
			wantCode(t, err, ErrToolDiffers.Code)
			if state() != "allowed" {
				t.Fatal("disabled for everybody by one member:", state())
			}
			_, err = w.call(w.ai("adam"), "shop__add", `{}`)
			wantCode(t, err, ErrToolChanged.Code)
			if state() != "pending" {
				t.Error("the owner's own account changed:", state())
			}
		})
	}
}

func TestAChangedKeyAsksToConnectAgain(t *testing.T) {
	w, sh := newWorld(t), newShop(t)
	id := w.server("shop", sh.URL, "bearer", "household")
	w.must(w.s.SetSecret(ctx, w.web("adam"), id, "token"))
	ids := w.approve(id, map[string]string{"add": ClassChange})
	w.grant(ids["add"], "eva")
	s, err := New(Config{Pool: w.pool, SecretKey: []byte("ffffffffffffffffffffffffffffffff"), Gateway: w.gw, BaseURL: baseURL})
	w.must(err)
	w.s = s
	_, err = w.call(w.ai("eva"), "shop__add", `{}`)
	wantCode(t, err, ErrNeedsReconnect.Code)
	var status string
	w.must(w.pool.QueryRow(ctx, `SELECT status FROM mcp_accounts`).Scan(&status))
	if status != "needs_reconnect" {
		t.Error(status)
	}
}

func TestOneUnreadableSecretDoesNotStopTheHelper(t *testing.T) {
	w := newWorld(t)
	dir := apps.Dir(t.TempDir())
	service := func(key string) *Service {
		s, err := New(Config{Pool: w.pool, SecretKey: []byte(key), Gateway: w.gw, BaseURL: baseURL, AppDir: dir})
		w.must(err)
		return s
	}
	s := service(string(secretKey))
	owner := w.web("adam")
	add := func(slug string) string {
		id, err := s.AddApp(ctx, owner, AppInput{Definition: apps.Definition{Slug: slug, Name: slug, Kind: apps.KindImage,
			Reference: "reg.example/x/y:1", Memory: "256M", CPUs: "1"}})
		w.must(err)
		return id
	}
	states := func() map[string]string {
		req, err := dir.Request()
		w.must(err)
		out := map[string]string{}
		for _, a := range req.Apps {
			out[a.Definition.Slug] = a.State
		}
		return out
	}
	one, two := add("one"), add("two")
	// A process with another HUB_SECRET_KEY.
	s2 := service("ffffffffffffffffffffffffffffffff")
	if err := s2.SetAppRunning(ctx, owner, two, false); err != nil {
		t.Error("a stop that reached the helper is reported as failed", err)
	}
	if got := states(); got["two"] != apps.StateStopped || got["one"] != apps.StateRunning {
		t.Error("stop never reaches the helper", got)
	}
	if err := s2.SetAppRunning(ctx, owner, two, true); err == nil {
		t.Error("an app that cannot run is reported as started")
	}
	w.must(s2.SetAppRunning(ctx, owner, two, false))
	list, err := s2.Apps(ctx, owner)
	if err != nil || len(list) != 2 || !list[0].SecretsLost || !list[1].SecretsLost {
		t.Error("the unreadable secrets are not told", list, err)
	}
	for _, id := range []string{one, two} {
		if _, err := dir.Secrets(id); err == nil {
			t.Error("the helper can install with secrets that may be stale", id)
		}
	}
	if err := s2.Sweep(ctx); err == nil {
		t.Error("the sweep says nothing")
	}
	// A broken report of the helper stops nothing either.
	w.must(writeBroken(dir))
	if err := s.SetAppRunning(ctx, owner, one, false); err != nil {
		t.Error(err)
	}
	if got := states(); got["one"] != apps.StateStopped {
		t.Error(got)
	}
	list, err = s.Apps(ctx, owner)
	if err != nil || len(list) != 2 || list[0].SecretsLost {
		t.Error(list, err)
	}
}

func TestOneServerTakesABoundedShareOfSlots(t *testing.T) {
	w := newWorld(t)
	var free []func()
	for i := range maxCalls {
		release, err := w.s.enter(ctx, fmt.Sprint("server", i/maxCallsPerServer))
		w.must(err)
		free = append(free, release)
		if i == maxCallsPerServer-1 {
			_, err := w.s.enter(ctx, "server0")
			wantCode(t, err, ErrBusy.Code)
		}
	}
	_, err := w.s.enter(ctx, "another")
	wantCode(t, err, ErrBusy.Code)
	free[0]()
	release, err := w.s.enter(ctx, "another")
	w.must(err)
	release()
	if maxCallsPerServer*3 > maxCalls {
		t.Error("one server may take more than a third")
	}
}

func writeBroken(dir apps.Dir) error {
	return os.WriteFile(filepath.Join(string(dir), apps.StatusFile), []byte("{"), 0o600)
}

// While an order is being written down as started, a withdrawal waits.
func TestAWithdrawalWaitsForAStart(t *testing.T) {
	w, _, _, ids := orderShop(t)
	owner := w.web("adam")
	start, err := w.pool.Begin(ctx)
	w.must(err)
	defer func() { _ = start.Rollback(ctx) }()
	w.must(holdPermissions(ctx, start))
	done := make(chan error, 1)
	go func() { done <- w.s.SetGrant(ctx, owner, ids["order"], "eva", false) }()
	select {
	case err := <-done:
		t.Fatal("withdrawn in the middle of a start", err)
	case <-time.After(500 * time.Millisecond):
	}
	w.must(start.Commit(ctx))
	w.must(<-done)
}

func TestASilentExternalSignInCannotConfirm(t *testing.T) {
	w, sh, _, _ := orderShop(t)
	web := w.web("eva")
	c := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	// As identity.MarkStaleSignIn does after a silent answer of the provider.
	_, err := w.pool.Exec(ctx, `UPDATE connections SET scope=$2 WHERE id=$1`, web.ConnectionID, identity.StaleSignIn)
	w.must(err)
	if _, err := w.s.Confirm(ctx, web, c.ID, c.Hash, false); !errors.Is(err, ErrReauth) || len(sh.seen()) != 0 {
		t.Error(err, sh.seen())
	}
}

func (w *world) withKey(key string, dir apps.Dir) *Service {
	w.t.Helper()
	s, err := New(Config{Pool: w.pool, SecretKey: []byte(key), Gateway: w.gw, BaseURL: baseURL, AppDir: dir})
	w.must(err)
	return s
}

const otherKey = "ffffffffffffffffffffffffffffffff"

func TestUnreadableAppSecretsAreEnteredAnew(t *testing.T) {
	w := newWorld(t)
	dir := apps.Dir(t.TempDir())
	owner := w.web("adam")
	def := apps.Definition{Slug: "notes", Name: "Notes", Kind: apps.KindImage, Reference: "reg.example/x/y:1", Memory: "256M", CPUs: "1",
		Secrets: []string{"TOKEN", "OTHER"}}
	id, err := w.withKey(string(secretKey), dir).AddApp(ctx, owner, AppInput{def, map[string]string{"TOKEN": "a", "OTHER": "b"}})
	w.must(err)
	s := w.withKey(otherKey, dir)
	// Nothing of the old values can be kept: every one has to be typed.
	err = s.UpdateApp(ctx, owner, id, AppInput{def, map[string]string{"TOKEN": "new"}})
	wantCode(t, err, "invalid_request")
	w.must(s.UpdateApp(ctx, owner, id, AppInput{def, map[string]string{"TOKEN": "new", "OTHER": "newer"}}))
	secrets, err := dir.Secrets(id)
	w.must(err)
	if secrets.Env["TOKEN"] != "new" || secrets.Env["OTHER"] != "newer" || secrets.BridgeKey == "" {
		t.Error(secrets)
	}
	list, err := s.Apps(ctx, owner)
	if err != nil || len(list) != 1 || list[0].SecretsLost {
		t.Error(list, err)
	}
	server, err := s.server(ctx, id)
	w.must(err)
	if auth, _, err := s.credential(ctx, server, w.people["adam"].ID); err != nil || auth.Token != secrets.BridgeKey {
		t.Error("the key of the bridge is not sealed anew", err)
	}
}

func TestAnUnreadableClientIsEnteredAnew(t *testing.T) {
	w, a := newWorld(t), newAuthShop(t)
	owner := w.web("adam")
	id, err := w.s.AddServer(ctx, owner, ServerInput{Slug: "shop", Name: "Shop", Kind: "remote", URL: a.front.URL + "/mcp",
		AllowPrivate: true, Auth: "oauth", AccountMode: "household", ClientID: "mine", ClientSecret: "old"})
	w.must(err)
	s := w.withKey(otherKey, "")
	list, err := s.Servers(ctx, owner)
	w.must(err)
	if !list[0].ClientLost {
		t.Error("not told")
	}
	wantCode(t, s.SetClient(ctx, w.web("eva"), id, "evil", ""), "forbidden")
	wantCode(t, s.SetClient(ctx, owner, id, "", "x"), "invalid_request")
	w.must(s.SetClient(ctx, owner, id, "mine2", "shh"))
	list, err = s.Servers(ctx, owner)
	w.must(err)
	if list[0].ClientLost {
		t.Error("still lost")
	}
	to, err := s.StartLink(ctx, owner, id)
	w.must(err)
	if !strings.Contains(to, "client_id=mine2") {
		t.Error(to)
	}
	other := w.server("plain", a.front.URL+"/mcp", "bearer", "household")
	wantCode(t, w.s.SetClient(ctx, owner, other, "c", ""), "invalid_request")
}

func TestSwitchingThePartOffCancelsWaitingOrders(t *testing.T) {
	w, sh, _, _ := orderShop(t)
	web, owner := w.web("eva"), w.web("adam")
	on := true
	w.s.cfg.On = func(context.Context) bool { return on }
	first := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	wantCode(t, w.s.CancelWaiting(ctx, web), "forbidden")
	w.must(w.s.CancelWaiting(ctx, owner))
	if w.state(first.ID) != "canceled" {
		t.Error(w.state(first.ID))
	}
	// Switched off by any other way: the sweep does it.
	second := w.waiting(w.ai("eva"), web, "shop__order", `{}`)
	on = false
	w.must(w.s.Sweep(ctx))
	on = true
	if _, err := w.s.Confirm(ctx, web, second.ID, second.Hash, false); err == nil || len(sh.seen()) != 0 {
		t.Error("revived", err, sh.seen())
	}
	if w.state(second.ID) != "canceled" {
		t.Error(w.state(second.ID))
	}
}

func TestARepeatIsRecognisedByMeaning(t *testing.T) {
	w, sh, _, _ := orderShop(t)
	web, ai := w.web("eva"), w.ai("eva")
	first := w.waiting(ai, web, "shop__order", `{"a":1,"b":{"x":"A","y":12345678901234567890},"c":[1,2]}`)
	_, err := w.s.Confirm(ctx, web, first.ID, first.Hash, false)
	w.must(err)
	same := `{"c":[1,2],"b":{"y":12345678901234567890,"x":"\u0041"},"a":1}`
	again := w.waiting(ai, web, "shop__order", same)
	if again.Earlier == nil {
		t.Error("the same order in another order of keys")
	}
	if again.Arguments != same || again.Hash != hashArguments([]byte(same)) {
		t.Error("the bytes to be sent changed", again.Arguments)
	}
	for _, other := range []string{
		`{"a":1,"b":{"x":"A","y":12345678901234567891},"c":[1,2]}`,
		`{"a":1,"b":{"x":"A","y":12345678901234567890},"c":[2,1]}`,
		`{"a":"1","b":{"x":"A","y":12345678901234567890},"c":[1,2]}`,
	} {
		if c := w.waiting(ai, web, "shop__order", other); c.Earlier != nil {
			t.Error("another order", other)
		}
	}
	if len(sh.seen()) != 1 {
		t.Error(sh.seen())
	}
}

// An order made before the part was last switched on is gone, however the
// switching went and whether anybody noticed it in between.
func TestAnOrderOlderThanTheSwitchingOnIsCancelled(t *testing.T) {
	w, sh, _, _ := orderShop(t)
	web, ai := w.web("eva"), w.ai("eva")
	since := time.Now().Add(-time.Hour)
	w.s.cfg.Since = func(context.Context) time.Time { return since }
	first := w.waiting(ai, web, "shop__order", `{"n":1}`)
	since = time.Now() // off and on again, faster than the sweep
	if _, err := w.s.Confirm(ctx, web, first.ID, first.Hash, false); err == nil || len(sh.seen()) != 0 {
		t.Error("revived", err, sh.seen())
	}
	if w.state(first.ID) != "canceled" {
		t.Error(w.state(first.ID))
	}
	since = time.Now().Add(-time.Hour)
	second := w.waiting(ai, web, "shop__order", `{"n":2}`)
	since = time.Now()
	w.must(w.s.Sweep(ctx))
	if w.state(second.ID) != "canceled" {
		t.Error("the sweep left it", w.state(second.ID))
	}
	// A later one is confirmed as usual.
	third := w.waiting(ai, web, "shop__order", `{"n":3}`)
	w.must(w.s.Sweep(ctx))
	if got, err := w.s.Confirm(ctx, web, third.ID, third.Hash, false); err != nil || got.State != "done" {
		t.Error(got, err)
	}
	// Switched off between the two readings of the record: not confirmed.
	fourth := w.waiting(ai, web, "shop__order", `{"n":4}`)
	since = time.Time{}
	if _, err := w.s.Confirm(ctx, web, fourth.ID, fourth.Hash, false); err == nil {
		t.Error("confirmed with the switch unknown")
	}
}
