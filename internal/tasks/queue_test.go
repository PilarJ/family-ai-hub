package tasks

import (
	"math/rand"
	"sync"
	"testing"

	"familyhub/internal/domain"
)

func TestWorkersCompete(t *testing.T) {
	w := newWorld(t)
	a, b := w.node("a", "simulator", "home"), w.node("b", "simulator", "home")
	for i := range 20 {
		w.haTask(string(rune('a' + i)))
	}
	var mu sync.Mutex
	owner := map[string]string{}
	var wg sync.WaitGroup
	for _, n := range []*domain.Node{a, b, a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				got, err := w.s.Claim(ctx, n, domain.ClaimRequest{Engine: n.Engine})
				if err != nil {
					t.Error(err)
					return
				}
				if got == nil {
					return
				}
				mu.Lock()
				if _, dup := owner[got.TaskID]; dup {
					t.Error("task claimed twice")
				}
				owner[got.TaskID] = n.Name
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(owner) != 20 {
		t.Fatalf("claimed %d", len(owner))
	}
}

func TestCrashedWorkerAndLateResult(t *testing.T) {
	w := newWorld(t)
	a, b := w.node("a", "simulator", "home"), w.node("b", "simulator", "home")
	task := w.haTask("1")
	first := w.mustClaim(a)
	if w.claim(b) != nil {
		t.Fatal("live lease was taken")
	}
	// Another node cannot use the lease.
	_, err := w.s.Heartbeat(ctx, b, task.ID, domain.HeartbeatRequest{LeaseID: first.LeaseID})
	wantErr(t, err, domain.ErrLeaseLost)
	wantErr(t, w.s.Complete(ctx, b, task.ID, proposal(first.LeaseID, goodFiles())), domain.ErrLeaseLost)

	w.expireLease(task.ID)
	_, err = w.s.Heartbeat(ctx, a, task.ID, domain.HeartbeatRequest{LeaseID: first.LeaseID})
	wantErr(t, err, domain.ErrLeaseLost)
	wantErr(t, w.s.Complete(ctx, a, task.ID, proposal(first.LeaseID, goodFiles())), domain.ErrLeaseLost)

	second := w.mustClaim(b) // without Sweep
	if second.Attempt != 2 || second.LeaseID == first.LeaseID {
		t.Fatalf("%+v", second)
	}
	events := w.count(`SELECT count(*) FROM task_events`)
	wantErr(t, w.s.Complete(ctx, a, task.ID, proposal(first.LeaseID, goodFiles())), domain.ErrLeaseLost)
	w.state(task.ID, domain.StateRunning)
	if w.count(`SELECT count(*) FROM task_events`) != events || w.count(`SELECT count(*) FROM proposals`) != 0 {
		t.Fatal("late result changed something")
	}

	hb, err := w.s.Heartbeat(ctx, b, task.ID, domain.HeartbeatRequest{LeaseID: second.LeaseID, Phase: "validating"})
	w.must(err)
	if hb.Cancel || !hb.LeaseUntil.After(second.LeaseUntil) {
		t.Fatalf("%+v", hb)
	}
	w.state(task.ID, domain.StateValidating)
	res := proposal(second.LeaseID, goodFiles())
	w.must(w.s.Complete(ctx, b, task.ID, res))
	w.must(w.s.Complete(ctx, b, task.ID, res)) // identical redelivery
	wantErr(t, w.s.Complete(ctx, a, task.ID, res), domain.ErrLeaseLost)
	changed := res
	changed.Summary = "jiné"
	wantErr(t, w.s.Complete(ctx, b, task.ID, changed), domain.ErrLeaseLost)
	if w.count(`SELECT count(*) FROM proposals`) != 1 {
		t.Fatal("duplicate proposal")
	}
}

func TestAttemptsAndRetry(t *testing.T) {
	w := newWorld(t)
	n := w.node("a", "simulator", "home")
	task := w.haTask("1")
	for range 5 { // graceful hand-back costs nothing
		a := w.mustClaim(n)
		if a.Attempt != 1 {
			t.Fatalf("attempt %d", a.Attempt)
		}
		w.must(w.s.Complete(ctx, n, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeRetry}))
	}
	for range domain.TaskTypes[domain.TaskHAPropose].MaxAttempts {
		w.mustClaim(n)
		w.expireLease(task.ID)
	}
	if w.claim(n) != nil {
		t.Fatal("claimed beyond max attempts")
	}
	w.state(task.ID, domain.StateFailed)
	if got := w.get("anna", task.ID); got.ErrorCode != "attempts_exhausted" || got.FinishedAt == nil {
		t.Fatalf("%+v", got)
	}

	// The same through Sweep.
	task = w.haTask("2")
	w.mustClaim(n)
	w.expireLease(task.ID)
	w.must(w.s.Sweep(ctx))
	w.state(task.ID, domain.StateQueued)
}

func TestOutcomeMustMatchOperation(t *testing.T) {
	w := newWorld(t)
	n := w.node("a", "simulator", "home")
	task := w.haTask("1")
	a := w.mustClaim(n)
	for _, o := range []domain.Outcome{domain.OutcomeApplied, domain.OutcomeCompleted, "bogus"} {
		wantErr(t, w.s.Complete(ctx, n, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: o}), domain.ErrInvalid)
	}
	w.state(task.ID, domain.StateRunning)
	// The lease survived the refused deliveries.
	w.must(w.s.Complete(ctx, n, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeFailed, ErrorMessage: "x\x00y"}))
	w.state(task.ID, domain.StateFailed)
}

func TestCompletedWithoutDeployment(t *testing.T) {
	w := newWorld(t)
	w.s = New(Config{Pool: w.pool, Demo: true})
	n := w.node("a", "simulator", "text")
	task := w.create("anna", input(domain.TaskTextSummarize, "family", "1"))
	a := w.mustClaim(n)
	w.must(w.s.Complete(ctx, n, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeCompleted,
		Summary: "shrnutí", Diff: "--- a\n+++ b\n", Output: []byte(`{"n":1}`)}))
	got := w.get("anna", task.ID)
	if got.State != domain.StateVerified || !got.Demo || !got.Result.Demo || !a.Demo || got.Result.Timing == nil ||
		got.Result.Diff == "" {
		t.Fatalf("%+v %+v", got, got.Result)
	}
	evs, err := w.s.Events(ctx, w.pat("anna"), task.ID)
	w.must(err)
	var path []domain.TaskState
	for _, e := range evs {
		path = append(path, e.To)
	}
	if len(path) != 5 || path[3] != domain.StateValidating || evs[2].Note != noteResultReceived {
		t.Fatalf("events %v", path)
	}
	// Readers without write access see no diff.
	reader := w.pat("anna")
	for i := range reader.Access {
		if reader.Access[i].Space.Slug == "family" {
			reader.Access[i].Role = domain.RoleMember
		}
	}
	g, err := w.s.Get(ctx, reader, task.ID)
	w.must(err)
	if g.Result.Diff != "" {
		t.Fatal("diff leaked to a reader")
	}
}

func TestCancelWhileRunning(t *testing.T) {
	w := newWorld(t)
	n := w.node("a", "simulator", "home")
	task := w.haTask("1")
	a := w.mustClaim(n)
	got, err := w.s.Cancel(ctx, w.pat("anna"), task.ID)
	w.must(err)
	if got.State != domain.StateCancelled {
		t.Fatal(got.State)
	}
	hb, err := w.s.Heartbeat(ctx, n, task.ID, domain.HeartbeatRequest{LeaseID: a.LeaseID})
	w.must(err)
	if !hb.Cancel {
		t.Fatal("worker was not told to stop")
	}
	wantErr(t, w.s.Complete(ctx, n, task.ID, proposal(a.LeaseID, goodFiles())), domain.ErrLeaseLost)
	w.state(task.ID, domain.StateCancelled)
	_, err = w.s.Cancel(ctx, w.pat("anna"), task.ID)
	w.must(err)
}

func TestNodes(t *testing.T) {
	w := newWorld(t)
	for _, bad := range []domain.Node{
		{Name: "x", Kind: "applier", Engine: "local", Queues: []string{"home"}, Operations: []domain.Operation{domain.OpPropose}},
		{Name: "x", Kind: "simulator", Engine: "local", Queues: []string{"home"}, Operations: []domain.Operation{domain.OpApply}},
		{Name: "x", Kind: "shell", Engine: "local", Queues: []string{"home"}, Operations: []domain.Operation{domain.OpPropose}},
		{Name: "x", Kind: "simulator", Engine: "local", Operations: []domain.Operation{domain.OpPropose}},
	} {
		_, _, err := w.s.CreateNode(ctx, bad)
		wantErr(t, err, domain.ErrInvalid)
	}
	spec := domain.Node{Name: "a", Kind: "simulator", Engine: "local", Queues: []string{"home"}, Operations: []domain.Operation{domain.OpPropose}}
	_, token, err := w.s.CreateNode(ctx, spec)
	w.must(err)
	_, _, err = w.s.CreateNode(ctx, spec)
	wantErr(t, err, domain.ErrStateConflict)
	_, err = w.s.AuthenticateNode(ctx, "hubn_wrong")
	wantErr(t, err, domain.ErrUnauthorized)
	n, err := w.s.AuthenticateNode(ctx, token)
	w.must(err)
	list, err := w.s.ListNodes(ctx)
	w.must(err)
	if len(list) != 1 || !list[0].Online || list[0].LastSeenAt == nil {
		t.Fatalf("%+v", list)
	}
	task := w.haTask("1")
	a := w.mustClaim(n)
	if list, err = w.s.ListNodes(ctx); err != nil || list[0].Version != "test" {
		t.Fatal("version not stored", err)
	}

	w.must(w.s.RevokeNode(ctx, "a"))
	w.state(task.ID, domain.StateQueued)
	_, err = w.s.AuthenticateNode(ctx, token)
	wantErr(t, err, domain.ErrUnauthorized)
	_, err = w.s.Claim(ctx, n, domain.ClaimRequest{Engine: n.Engine})
	wantErr(t, err, domain.ErrUnauthorized)
	_, err = w.s.Heartbeat(ctx, n, task.ID, domain.HeartbeatRequest{LeaseID: a.LeaseID})
	wantErr(t, err, domain.ErrUnauthorized)
	wantErr(t, w.s.Complete(ctx, n, task.ID, proposal(a.LeaseID, goodFiles())), domain.ErrUnauthorized)
	w.must(w.s.RevokeNode(ctx, "a"))
	wantErr(t, w.s.RevokeNode(ctx, "nope"), domain.ErrNotFound)
}

func TestParallelSweepAndDeadline(t *testing.T) {
	w := newWorld(t)
	for i := range 30 {
		w.haTask(string(rune('A' + i)))
	}
	w.exec(`UPDATE tasks SET deadline=now()-interval '1 second'`)
	n := w.node("a", "simulator", "home")
	if w.claim(n) != nil {
		t.Fatal("claimed past deadline")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := w.s.Sweep(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if w.count(`SELECT count(*) FROM tasks WHERE state='expired' AND finished_at IS NOT NULL`) != 30 ||
		w.count(`SELECT count(*) FROM task_events WHERE to_state='expired'`) != 30 {
		t.Fatal("expiry incomplete or duplicated")
	}
}

// Random operations in random order must never produce an illegal transition.
func TestRandomOperationsKeepStateMachine(t *testing.T) {
	w := newWorld(t)
	worker, applier := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	rng := rand.New(rand.NewSource(1))
	var ids []string
	var held []*domain.Assignment
	outcomes := []domain.Outcome{domain.OutcomeProposal, domain.OutcomeProposal, domain.OutcomeFailed, domain.OutcomeRetry,
		domain.OutcomeApplied, domain.OutcomeApplied, domain.OutcomeBaseChanged, domain.OutcomeRolledBack,
		domain.OutcomeRollbackRequired, domain.OutcomeNotStarted, domain.OutcomeNotStarted}
	pick := func() string { return ids[rng.Intn(len(ids))] }
	for i := range 1500 {
		op := rng.Intn(10)
		if len(ids) == 0 || (op == 0 && len(ids) < 60) {
			ids = append(ids, w.haTask("p"+string(rune(1000+i))).ID)
			continue
		}
		switch op {
		case 1, 2:
			n := worker
			if op == 2 {
				n = applier
			}
			if a := w.claim(n); a != nil {
				held = append(held, a)
			}
		case 3, 4:
			if len(held) == 0 {
				continue
			}
			a := held[len(held)-1-rng.Intn(min(len(held), 4))]
			n := worker
			if a.Operation == domain.OpApply {
				n = applier
			}
			res := proposal(a.LeaseID, goodFiles())
			res.Outcome = outcomes[rng.Intn(len(outcomes))]
			_ = w.s.Complete(ctx, n, a.TaskID, res) // refusals are expected
		case 5:
			task, err := w.s.Get(ctx, w.session("anna"), pick())
			w.must(err)
			if task.Proposal != nil {
				_, _ = w.s.Decide(ctx, w.session("anna"), task.Proposal.ID, task.Proposal.Fingerprint, rng.Intn(4) != 0)
			}
		case 6:
			if rng.Intn(5) == 0 {
				_, _ = w.s.Cancel(ctx, w.pat("anna"), pick())
			} else {
				_, _ = w.s.ResolveRollback(ctx, w.session("anna"), pick(), "ok")
			}
		case 7:
			w.expireLease(pick())
		case 8:
			switch rng.Intn(20) {
			case 0:
				w.exec(`UPDATE tasks SET deadline=now() WHERE id=$1`, pick())
			case 1:
				w.exec(`UPDATE proposals SET expires_at=now() WHERE task_id=$1`, pick())
			default:
				w.exec(`UPDATE approvals SET expires_at=now() WHERE proposal_id IN (SELECT id FROM proposals WHERE task_id=$1)`, pick())
			}
		case 9:
			w.must(w.s.Sweep(ctx))
		}
	}
	rows, err := w.pool.Query(ctx, `SELECT e.task_id, e.from_state, e.to_state, t.state FROM task_events e
		JOIN tasks t ON t.id=e.task_id ORDER BY e.task_id, e.id`)
	w.must(err)
	defer rows.Close()
	last := map[string]domain.TaskState{}
	final := map[string]domain.TaskState{}
	reached := map[domain.TaskState]int{}
	for rows.Next() {
		var id string
		var from, to, state domain.TaskState
		w.must(rows.Scan(&id, &from, &to, &state))
		if from != last[id] {
			t.Fatalf("history has a gap: %s after %s", from, last[id])
		}
		if !(from == "" && to == domain.StateQueued) && from != to && !domain.CanTransition(from, to) {
			t.Fatalf("illegal transition %s -> %s", from, to)
		}
		last[id], final[id] = to, state
		reached[to]++
	}
	w.must(rows.Err())
	for id := range last {
		if last[id] != final[id] {
			t.Fatalf("state %s differs from history %s", final[id], last[id])
		}
	}
	t.Log(reached)
	if w.count(`SELECT count(*) FROM (SELECT proposal_id FROM approvals WHERE consumed_at IS NOT NULL
		AND invalidated_at IS NULL GROUP BY 1 HAVING count(*)>1) x`) != 0 {
		t.Fatal("approval consumed twice")
	}
}
