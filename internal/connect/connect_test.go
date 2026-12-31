package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"time"

	"familyhub/internal/apps"
	"familyhub/internal/domain"
	"familyhub/internal/gateway/gwapi"
)

// B06: two members and a shared account, no mixing, all kinds of credentials.
func TestAccountsNeverMix(t *testing.T) {
	w := newWorld(t)
	own, house, open, keyed := newShop(t), newShop(t), newShop(t), newShop(t)
	keyed.header = "X-Api-Key"
	ownID := w.server("own", own.URL, "bearer", "member")
	houseID := w.server("house", house.URL, "bearer", "household")
	openID := w.server("open", open.URL, "none", "household")
	keyedID := w.server("keyed", keyed.URL, "header", "member")

	adam, eva := w.web("adam"), w.web("eva")
	w.must(w.s.SetSecret(ctx, adam, ownID, "token-adam"))
	w.must(w.s.SetSecret(ctx, adam, houseID, "token-house"))
	w.must(w.s.SetSecret(ctx, adam, keyedID, "key-adam"))
	ids := map[string]map[string]string{}
	for slug, id := range map[string]string{"own": ownID, "house": houseID, "open": openID, "keyed": keyedID} {
		ids[slug] = w.approve(id, map[string]string{"cart": "read"})
		w.grant(ids[slug]["cart"], "adam")
		w.grant(ids[slug]["cart"], "eva")
	}
	// Eva has no account of her own yet: Adam's is never used for her.
	_, err := w.call(w.ai("eva"), "own__cart", `{}`)
	wantCode(t, err, "account_missing")
	wantCode(t, w.s.SetSecret(ctx, eva, houseID, "token-evil"), "forbidden")
	w.must(w.s.SetSecret(ctx, eva, ownID, "token-eva"))
	w.must(w.s.SetSecret(ctx, eva, keyedID, "key-eva"))

	want := map[string]map[string]string{
		"adam": {"own": "Bearer token-adam", "house": "Bearer token-house", "open": "", "keyed": "key-adam"},
		"eva":  {"own": "Bearer token-eva", "house": "Bearer token-house", "open": "", "keyed": "key-eva"},
	}
	var wg sync.WaitGroup
	for member, servers := range want {
		id := w.ai(member)
		for slug := range servers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, err := w.call(id, slug+"__cart", `{}`)
				if err != nil || !strings.HasPrefix(text(a), "data of") {
					t.Errorf("%s %s: %v %q", member, slug, err, text(a))
				}
			}()
		}
	}
	wg.Wait()
	// The servers saw the right credential.
	for s, wantSeen := range map[*shop][]string{
		own:   {"Bearer token-adam cart {}", "Bearer token-eva cart {}"},
		keyed: {"key-adam cart {}", "key-eva cart {}"},
		house: {"Bearer token-house cart {}", "Bearer token-house cart {}"},
		open:  {" cart {}", " cart {}"},
	} {
		got := s.seen()
		slices.Sort(got)
		slices.Sort(wantSeen)
		if !slices.Equal(got, wantSeen) {
			t.Error(got, wantSeen)
		}
	}

	// Swapping the sealed credentials in the database does not move an account.
	_, err = w.pool.Exec(ctx, `UPDATE mcp_accounts a SET sealed=b.sealed FROM mcp_accounts b
		WHERE a.server_id=$1 AND b.server_id=$1 AND a.principal_id=$2 AND b.principal_id=$3`,
		ownID, w.people["eva"].ID, w.people["adam"].ID)
	w.must(err)
	before := len(own.seen())
	if _, err := w.call(w.ai("eva"), "own__cart", `{}`); err == nil || len(own.seen()) != before {
		t.Fatal("another member's credential was used", err)
	}
	// No credential is stored or listed in the clear.
	var clear int
	w.must(w.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_accounts WHERE position('token-'::bytea in sealed) > 0`).Scan(&clear))
	accounts, err := w.s.MyAccounts(ctx, eva)
	w.must(err)
	raw, _ := json.Marshal(accounts)
	if clear != 0 || strings.Contains(string(raw), "token-") || strings.Contains(string(raw), "key-") {
		t.Fatal("credential in the clear", string(raw))
	}

	// Disconnect and removal of a member.
	w.must(w.s.Disconnect(ctx, eva, ownID))
	_, err = w.call(w.ai("eva"), "own__cart", `{}`)
	wantCode(t, err, "account_missing")
	_, err = w.pool.Exec(ctx, `UPDATE principals SET status='disabled' WHERE id=$1`, w.people["eva"].ID)
	w.must(err)
	var left int
	w.must(w.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM mcp_accounts WHERE principal_id=$1)
		+ (SELECT count(*) FROM mcp_grants WHERE principal_id=$1)`, w.people["eva"].ID).Scan(&left))
	if left != 0 {
		t.Fatal("left after removal", left)
	}
}

// B07: forbidden, new and changed tools cannot be called, revocation is
// immediate.
func TestPermissionsAndChangedTools(t *testing.T) {
	w := newWorld(t)
	s := newShop(t)
	server := w.server("shop", s.URL, "none", "household")
	ids := w.approve(server, nil)
	adam, eva := w.ai("adam"), w.ai("eva")

	// New tools are pending, even granted.
	w.grant(ids["cart"], "adam")
	if got := w.offered(adam); got != "" {
		t.Fatal("new tool offered:", got)
	}
	_, err := w.call(adam, "shop__cart", `{}`)
	wantCode(t, err, "not_found")

	ids = w.approve(server, map[string]string{"cart": "read", "add": "change"})
	if got := w.offered(adam); got != "shop__cart" {
		t.Fatal(got)
	}
	if got := w.offered(eva); got != "" {
		t.Fatal("default must deny:", got)
	}
	for _, id := range []*domain.Identity{eva, w.ai("baruska"), w.ai("mic")} {
		_, err = w.call(id, "shop__cart", `{}`)
		wantCode(t, err, "not_found")
	}
	_, err = w.call(adam, "shop__add", `{}`)
	wantCode(t, err, "not_found")
	// The voice device never gets a changing tool, whatever the owner clicks.
	wantCode(t, w.s.SetGrant(ctx, w.web("adam"), ids["add"], "mic", true), "forbidden")
	w.grant(ids["cart"], "mic")
	if got := w.offered(w.ai("mic")); got != "shop__cart" {
		t.Fatal(got)
	}
	w.must(w.s.Approve(ctx, w.web("adam"), ids["cart"], "change", w.fingerprint(server, "cart")))
	if got := w.offered(w.ai("mic")); got != "" {
		t.Fatal("voice got a changing tool:", got)
	}
	_, err = w.call(w.ai("mic"), "shop__cart", `{}`)
	wantCode(t, err, "not_found")

	// Revocation works in an open session: same identity, next call.
	_, err = w.call(adam, "shop__cart", `{}`)
	w.must(err)
	w.must(w.s.SetGrant(ctx, w.web("adam"), ids["cart"], "adam", false))
	_, err = w.call(adam, "shop__cart", `{}`)
	wantCode(t, err, "not_found")
	w.grant(ids["cart"], "adam")

	// A connection may hide a server.
	w.must(w.s.SetOffered(ctx, w.web("adam"), adam.ConnectionID, server, false))
	if got := w.offered(adam); got != "" {
		t.Fatal(got)
	}
	_, err = w.call(adam, "shop__cart", `{}`)
	wantCode(t, err, "not_found")
	wantCode(t, w.s.SetOffered(ctx, w.web("eva"), adam.ConnectionID, server, true), "not_found")
	w.must(w.s.SetOffered(ctx, w.web("adam"), adam.ConnectionID, server, true))

	// The server changes the description after approval: nothing is sent.
	s.tool("cart", "Show the cart and send it")
	before := len(s.seen())
	_, err = w.call(adam, "shop__cart", `{}`)
	wantCode(t, err, "tool_changed")
	if len(s.seen()) != before {
		t.Fatal("changed tool ran")
	}
	if got := w.offered(adam); got != "" {
		t.Fatal("changed tool offered:", got)
	}
	_, err = w.s.TestServer(ctx, w.web("adam"), server)
	w.must(err)
	wantCode(t, w.s.Approve(ctx, w.web("adam"), ids["cart"], "read", "stale"), "state_conflict")

	// Disabled server, and only the owner manages.
	w.must(w.s.Approve(ctx, w.web("adam"), ids["cart"], "read", w.fingerprint(server, "cart")))
	w.must(w.s.SetServerEnabled(ctx, w.web("adam"), server, false))
	_, err = w.call(adam, "shop__cart", `{}`)
	wantCode(t, err, "not_found")
	_, err = w.s.AddServer(ctx, w.web("eva"), ServerInput{Slug: "x", Name: "x", Kind: "remote", URL: s.URL, Auth: "none", AccountMode: "household"})
	wantCode(t, err, "forbidden")
	wantCode(t, w.s.SetGrant(ctx, adam, ids["cart"], "eva", true), "forbidden") // not an AI token
	w.must(w.s.RemoveServer(ctx, w.web("adam"), server))
}

// The class is the owner's; the server's hints only warn.
func TestMisleadingHintsWarnTheOwner(t *testing.T) {
	for _, tc := range []struct {
		class                 string
		readOnly, destructive bool
		warns                 bool
	}{
		{"read", false, true, true},
		{"read", false, false, true},
		{"read", true, false, false},
		{"order", true, false, false},
		{"change", false, true, true},
		{"", false, false, false},
	} {
		if got := Warning(tc.class, tc.readOnly, tc.destructive); (got != "") != tc.warns {
			t.Errorf("%+v: %q", tc, got)
		}
	}
}

func TestExposedNames(t *testing.T) {
	const slug = "abcdefghijklmnopqrstuvwx"
	long := strings.Repeat("a", 128)
	seen := map[string]bool{}
	for _, name := range []string{"cart", "cart.add", "cart/add", "cart_add", long, long + "b"} {
		got := exposedName(slug, name)
		if len(got) > 64 || seen[got] || !strings.HasPrefix(got, slug+"__") ||
			strings.ContainsAny(got, "./:") || got != exposedName(slug, name) {
			t.Error(name, got)
		}
		seen[got] = true
	}
	if exposedName("s", "cart_add") != "s__cart_add" {
		t.Error("plain names stay")
	}
}

// counting counts the calls that were sent and can break after one.
type counting struct {
	Gateway
	calls atomic.Int32
	after func()
	delay time.Duration
}

func (c *counting) Call(ctx context.Context, r gwapi.CallRequest) (*gwapi.CallResponse, error) {
	c.calls.Add(1)
	time.Sleep(c.delay)
	res, err := c.Gateway.Call(ctx, r)
	if c.after != nil {
		c.after()
	}
	return res, err
}

func orderWorld(t *testing.T) (*world, *shop, *counting, string, string) {
	w := newWorld(t)
	c := &counting{Gateway: w.gw}
	w.use(c)
	s := newShop(t)
	server := w.server("shop", s.URL, "bearer", "member")
	w.must(w.s.SetSecret(ctx, w.web("adam"), server, "token-adam"))
	ids := w.approve(server, map[string]string{"order": "order"})
	w.grant(ids["order"], "adam")
	return w, s, c, ids["order"], server
}

func (w *world) order(id *domain.Identity, args string) *Waiting {
	w.t.Helper()
	a, err := w.call(id, "shop__order", args)
	w.must(err)
	if a.Confirmation == nil {
		w.t.Fatal("no confirmation")
	}
	return a.Confirmation
}

// B08: no order without confirmation, not after a change of content, not twice.
func TestOrderNeedsAPerson(t *testing.T) {
	w, s, c, tool, server := orderWorld(t)
	ai := w.ai("adam")
	first := w.order(ai, `{"item":"milk","n":1}`)
	if len(s.seen()) != 0 || c.calls.Load() != 0 || !strings.HasPrefix(first.URL, baseURL+"/connections/mcp/confirmations/") {
		t.Fatal("sent before confirmation", s.seen(), first.URL)
	}
	if again := w.order(ai, `{"item":"milk","n":1}`); again.ID != first.ID {
		t.Fatal("same content, another confirmation")
	}
	web := w.web("adam")
	shown, err := w.s.Confirmation(ctx, web, first.ID)
	w.must(err)
	if shown.Arguments != `{"item":"milk","n":1}` || shown.Hash == "" || shown.State != "waiting" {
		t.Fatalf("%+v", shown)
	}
	// An AI token cannot confirm, another member cannot, an old sign-in cannot.
	_, err = w.s.Confirm(ctx, ai, first.ID, shown.Hash, false)
	wantCode(t, err, "forbidden")
	_, err = w.s.Confirm(ctx, w.web("eva"), first.ID, shown.Hash, false)
	wantCode(t, err, "not_found")
	old := w.web("adam")
	_, err = w.pool.Exec(ctx, `UPDATE connections SET created_at=now()-interval '1 hour' WHERE id=$1`, old.ConnectionID)
	w.must(err)
	_, err = w.s.Confirm(ctx, old, first.ID, shown.Hash, false)
	wantCode(t, err, "reauth_required")
	_, err = w.s.Confirm(ctx, web, first.ID, "another", false)
	wantCode(t, err, "approval_invalid")

	// Changed content cancels the older one.
	second := w.order(ai, `{"item":"milk","n":100}`)
	_, err = w.s.Confirm(ctx, web, first.ID, shown.Hash, false)
	wantCode(t, err, "approval_invalid")

	// Many confirmations at once: exactly one attempt.
	c.delay = 100 * time.Millisecond
	shown, err = w.s.Confirmation(ctx, web, second.ID)
	w.must(err)
	var wg sync.WaitGroup
	var done atomic.Int32
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := w.s.Confirm(ctx, web, second.ID, shown.Hash, false)
			if err == nil {
				if got.State != "done" || !strings.Contains(got.Result, "data of") {
					t.Error(got.State, got.Result)
				}
				done.Add(1)
			}
		}()
	}
	wg.Wait()
	if done.Load() != 1 || c.calls.Load() != 1 || len(s.seen()) != 1 || s.seen()[0] != `Bearer token-adam order {"item":"milk","n":100}` {
		t.Fatal(done.Load(), c.calls.Load(), s.seen())
	}

	// Expiry, rejection, another account, withdrawn permission, changed tool.
	c.delay = 0
	for i, p := range []struct {
		name, code string
		change     func(id string)
	}{
		{"expired", "approval_invalid", func(id string) {
			_, err := w.pool.Exec(ctx, `UPDATE mcp_confirmations SET expires_at=now()-interval '1 second' WHERE id=$1`, id)
			w.must(err)
		}},
		{"rejected", "approval_invalid", func(id string) { w.must(w.s.Reject(ctx, web, id)) }},
		{"reconnected", "approval_invalid", func(string) { w.must(w.s.SetSecret(ctx, web, server, "token-other")) }},
		{"not granted", "approval_invalid", func(string) { w.must(w.s.SetGrant(ctx, web, tool, "adam", false)) }},
		{"changed tool", "tool_changed", func(string) { s.tool("order", "Send the order twice") }},
	} {
		w.grant(tool, "adam")
		waiting := w.order(ai, fmt.Sprintf(`{"n":%d}`, i))
		shown, err := w.s.Confirmation(ctx, web, waiting.ID)
		w.must(err)
		p.change(waiting.ID)
		got, err := w.s.Confirm(ctx, web, waiting.ID, shown.Hash, false)
		if p.code == "tool_changed" {
			// The server changed it since the last listing: the gateway refuses.
			w.must(err)
			if got.State != "failed" || got.ErrorCode != "tool_changed" {
				t.Fatal(p.name, got.State, got.ErrorCode)
			}
		} else {
			wantCode(t, err, p.code)
		}
		if len(s.seen()) != 1 {
			t.Fatal(p.name, "sent", s.seen())
		}
	}
}

// A crash between sending and recording leaves the order unknown, and it is
// never sent again.
func TestCrashAfterSendingIsUnknown(t *testing.T) {
	w, s, c, _, _ := orderWorld(t)
	waiting := w.order(w.ai("adam"), `{}`)
	web := w.web("adam")
	shown, err := w.s.Confirmation(ctx, web, waiting.ID)
	w.must(err)
	c.after = func() { panic("crash") }
	func() {
		defer func() { _ = recover() }()
		_, _ = w.s.Confirm(ctx, web, waiting.ID, shown.Hash, false)
		t.Error("no crash")
	}()
	c.after = nil
	w.use(c) // restart
	w.must(w.s.Sweep(ctx))
	_, err = w.s.Confirm(ctx, web, waiting.ID, shown.Hash, false)
	wantCode(t, err, "approval_invalid")
	_, err = w.pool.Exec(ctx, `UPDATE mcp_confirmations SET decided_at=now()-interval '10 minutes' WHERE id=$1`, waiting.ID)
	w.must(err)
	w.must(w.s.Sweep(ctx))
	got, err := w.s.Confirmation(ctx, web, waiting.ID)
	w.must(err)
	if got.State != "unknown" || c.calls.Load() != 1 || len(s.seen()) != 1 {
		t.Fatal(got.State, c.calls.Load(), s.seen())
	}
	// The same content again is a new question for a person, not a repeat.
	if next := w.order(w.ai("adam"), `{}`); next.ID == waiting.ID || len(s.seen()) != 1 {
		t.Fatal("repeated")
	}
}

// B10: a hanging server takes only its own slots.
func TestHangingServerDoesNotPileUp(t *testing.T) {
	w := newWorld(t)
	slow, fast := newShop(t), newShop(t)
	for slug, s := range map[string]*shop{"slow": slow, "fast": fast} {
		ids := w.approve(w.server(slug, s.URL, "none", "household"), map[string]string{"cart": "read"})
		w.grant(ids["cart"], "adam")
	}
	hang := make(chan struct{})
	slow.mu.Lock()
	slow.hang = hang
	slow.mu.Unlock()
	ai := w.ai("adam")
	callCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var busy atomic.Int32
	for range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := w.s.Call(callCtx, ai, "slow__cart", json.RawMessage(`{}`))
			if err != nil && domain.AsError(err).Code == "busy" {
				busy.Add(1)
			}
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); busy.Load() < 40-gwapi.PerServerCalls; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("calls wait in line:", busy.Load())
		}
	}
	// The database and the other server are free.
	start := time.Now()
	_, err := w.call(ai, "fast__cart", `{}`)
	w.must(err)
	// Listing needs no gateway at all.
	w.gateway.Listener.Close()
	if got := w.offered(ai); !strings.Contains(got, "slow__cart") || time.Since(start) > 5*time.Second {
		t.Fatal(got, time.Since(start))
	}
	cancel()
	close(hang)
	wg.Wait()
}

// The audit says who called what with which result, and nothing of the content.
func TestAuditWithoutContent(t *testing.T) {
	w := newWorld(t)
	s := newShop(t)
	server := w.server("shop", s.URL, "bearer", "household")
	w.must(w.s.SetSecret(ctx, w.web("adam"), server, "token-secret-value"))
	ids := w.approve(server, map[string]string{"cart": "read"})
	w.grant(ids["cart"], "adam")
	_, err := w.call(w.ai("adam"), "shop__cart", `{"q":"private words"}`)
	w.must(err)
	var rows, leaks int
	w.must(w.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE operation='mcp.call' AND object_id='shop__cart' AND outcome='ok'),
		count(*) FILTER (WHERE audit::text ~ 'private words|token-secret|data of') FROM audit`).Scan(&rows, &leaks))
	if rows != 1 || leaks != 0 {
		t.Fatal(rows, leaks)
	}
	var out strings.Builder
	w.must(w.s.Metrics(ctx, &out))
	if !strings.Contains(out.String(), `hubd_mcp_calls_total{result="ok"} 1`) || strings.Contains(out.String(), "cart") {
		t.Fatal(out.String())
	}
}

// Another adult's order does not exist for the owner.
func TestOwnerDoesNotSeeAnotherAdultsOrders(t *testing.T) {
	w, _, _, tool, server := orderWorld(t)
	w.grant(tool, "eva")
	w.must(w.s.SetSecret(ctx, w.web("eva"), server, "token-eva"))
	order := w.order(w.ai("eva"), `{"item":"surprise"}`)
	owner := w.web("adam")
	list, err := w.s.Confirmations(ctx, owner)
	w.must(err)
	if len(list) != 0 {
		t.Fatalf("%+v", list)
	}
	_, err = w.s.Confirmation(ctx, owner, order.ID)
	wantCode(t, err, "not_found")
	wantCode(t, w.s.Reject(ctx, owner, order.ID), "not_found")
	accounts, err := w.s.MyAccounts(ctx, owner)
	w.must(err)
	for _, a := range accounts {
		if a.Status != "connected" { // his own, nothing about hers
			t.Fatalf("%+v", a)
		}
	}
}

// A part that is off offers and sends nothing; the data stay.
func TestPartSwitchedOff(t *testing.T) {
	w, s, c, _, _ := orderWorld(t)
	ai, web := w.ai("adam"), w.web("adam")
	order := w.order(ai, `{}`)
	shown, err := w.s.Confirmation(ctx, web, order.ID)
	w.must(err)
	on := false
	w.s.cfg.On = func(context.Context) bool { return on }
	if got := w.offered(ai); got != "" {
		t.Fatal(got)
	}
	_, err = w.call(ai, "shop__order", `{}`)
	wantCode(t, err, "not_found")
	_, err = w.s.Confirm(ctx, web, order.ID, shown.Hash, false)
	wantCode(t, err, "forbidden")
	if c.calls.Load() != 0 || len(s.seen()) != 0 {
		t.Fatal("sent", s.seen())
	}
	on = true
	got, err := w.s.Confirm(ctx, web, order.ID, shown.Hash, false)
	w.must(err)
	if got.State != "done" {
		t.Fatal(got.State)
	}
}

// The key of a local app is the Hub's own: it is no account of anybody.
func TestAppKeyIsNotAnAccount(t *testing.T) {
	w := newWorld(t)
	w.s.cfg.AppDir = apps.Dir(t.TempDir())
	owner := w.web("adam")
	id, err := w.s.AddApp(ctx, owner, AppInput{Definition: apps.Definition{Slug: "notes", Name: "Poznámky", Kind: apps.KindNPM,
		Reference: "notes@1.0.0", Memory: "256M", CPUs: "0.5"}})
	w.must(err)
	wantCode(t, w.s.SetSecret(ctx, owner, id, "mine"), "forbidden")
	wantCode(t, w.s.Disconnect(ctx, owner, id), "forbidden")
	if accounts, err := w.s.MyAccounts(ctx, owner); err != nil || len(accounts) != 0 {
		t.Fatal(accounts, err)
	}
}
