package tasks

import (
	"testing"

	"familyhub/internal/domain"
)

// N4: a second applier may only begin writing while the approval still holds.
func TestReconcileMayStartOnlyWithValidApproval(t *testing.T) {
	cases := map[string]struct {
		change string
		may    bool
	}{
		"unchanged":        {"", true},
		"approval expired": {`UPDATE approvals SET expires_at=now()-interval '1 second'`, false},
		"role removed":     {`UPDATE memberships SET revoked_at=now() WHERE role='home_admin'`, false},
		"account disabled": {`UPDATE principals SET status='disabled' WHERE name='anna'`, false},
		"account revoked":  {`UPDATE principals SET revoked_at=now() WHERE name='anna'`, false},
		"proposal expired": {`UPDATE proposals SET expires_at=now()-interval '1 second'`, false},
		"other approval":   {`UPDATE approvals SET fingerprint='x'`, false},
		"invalidated":      {`UPDATE approvals SET invalidated_at=now()`, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
			task := w.proposed(n, "1")
			w.approve(task)
			if first := w.mustClaim(ap); !first.Plan.MayStart || first.Plan.Reconcile {
				t.Fatalf("first claim: %+v", first.Plan)
			}
			w.expireLease(task.ID)
			if c.change != "" {
				w.exec(c.change)
			}
			a := w.mustClaim(ap)
			if !a.Plan.Reconcile || a.Plan.MayStart != c.may {
				t.Fatalf("may_start=%v, want %v", a.Plan.MayStart, c.may)
			}
		})
	}
}

func TestNotStartedReturnsToApproval(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	lapse := func(key string) (domain.Task, *domain.Assignment) {
		task := w.proposed(n, key)
		w.approve(task)
		w.mustClaim(ap)
		w.expireLease(task.ID)
		w.exec(`UPDATE approvals SET expires_at=now()-interval '1 second'`)
		return task, w.mustClaim(ap)
	}
	report := func(a *domain.Assignment) {
		res := domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeNotStarted}
		w.must(w.s.Complete(ctx, ap, a.TaskID, res))
		w.must(w.s.Complete(ctx, ap, a.TaskID, res))
	}

	task, a := lapse("1")
	report(a)
	got := w.get("anna", task.ID)
	if got.State != domain.StateAwaitingApproval || got.Proposal.Status != "open" || got.ApprovalPath == "" {
		t.Fatalf("%+v %+v", got, got.Proposal)
	}
	if w.claim(ap) != nil || w.count(`SELECT count(*) FROM approvals WHERE invalidated_at IS NULL`) != 0 {
		t.Fatal("the old approval is still usable")
	}
	w.approve(got)
	if again := w.mustClaim(ap); !again.Plan.MayStart || again.Plan.Reconcile || again.Attempt != 1 {
		t.Fatalf("%+v", again)
	}

	task, a = lapse("2")
	w.exec(`UPDATE proposals SET expires_at=now()-interval '1 second' WHERE task_id=$1`, task.ID)
	report(a)
	w.state(task.ID, domain.StateExpired)
	if w.count(`SELECT count(*) FROM proposals WHERE task_id=$1 AND status='expired'`, task.ID) != 1 {
		t.Fatal("proposal not expired")
	}
}

// N6: the registration of cloud work is enforced by the server.
func TestCloudWorkMustBeRegisteredAsCloud(t *testing.T) {
	w := newWorld(t)
	try := func(name, kind string, engine domain.Engine, queues ...string) error {
		_, _, err := w.s.CreateNode(ctx, domain.Node{Name: name, Kind: kind, Engine: engine, Queues: queues,
			Operations: []domain.Operation{domain.OpPropose}})
		return err
	}
	for i, err := range []error{
		try("a", "ha_bridge", domain.EngineLocal, "home"),
		try("b", "studio", domain.EngineLocal, "code"),
		try("c", "studio", domain.EngineLocal, "text", "code"),
		try("d", "studio", "", "text"),
		try("e", "simulator", "", "home"),
	} {
		if domain.AsError(err).Code != domain.ErrInvalid.Code {
			t.Errorf("case %d accepted: %v", i, err)
		}
	}
	w.must(try("f", "ha_bridge", domain.EngineCloud, "home"))
	w.must(try("g", "studio", domain.EngineCloud, "code"))
	w.must(try("h", "studio", domain.EngineLocal, "text"))
}

func TestClaimRefusesEngineMismatch(t *testing.T) {
	w := newWorld(t)
	n := w.node("w", "simulator", "home")
	task := w.haTask("1")
	problem := func() string {
		list, err := w.s.ListNodes(ctx)
		w.must(err)
		return list[0].Problem
	}
	for _, engine := range []domain.Engine{domain.EngineCloud, "", domain.EngineCloud} {
		a, err := w.s.Claim(ctx, n, domain.ClaimRequest{Engine: engine})
		wantErr(t, err, domain.ErrForbidden)
		if a != nil {
			t.Fatal("work handed out")
		}
	}
	w.state(task.ID, domain.StateQueued)
	list, err := w.s.ListNodes(ctx)
	w.must(err)
	if problem() == "" || list[0].Online {
		t.Fatalf("problem not visible: %q %+v", problem(), list[0])
	}
	// Polling must not flood the audit: one entry per distinct problem.
	if got := w.count(`SELECT count(*) FROM audit WHERE operation='node.claim_rejected' AND node_id=$1`, n.ID); got != 3 {
		t.Fatalf("audit entries: %d", got)
	}
	_, err = w.s.Claim(ctx, n, domain.ClaimRequest{Engine: domain.EngineCloud})
	wantErr(t, err, domain.ErrForbidden)
	if got := w.count(`SELECT count(*) FROM audit WHERE operation='node.claim_rejected'`); got != 3 {
		t.Fatalf("repeated problem audited again: %d", got)
	}
	w.mustClaim(n)
	if problem() != "" {
		t.Fatal("problem not cleared")
	}
}

// A registration made before the rule existed gets no work either.
func TestClaimRefusesLegacyLocalRegistration(t *testing.T) {
	w := newWorld(t)
	n := w.node("b", "ha_bridge", "home", func(n *domain.Node) { n.Engine = domain.EngineCloud })
	w.exec(`UPDATE nodes SET engine='local' WHERE id=$1`, n.ID)
	w.haTask("1")
	for _, engine := range []domain.Engine{domain.EngineLocal, domain.EngineCloud} {
		_, err := w.s.Claim(ctx, n, domain.ClaimRequest{Engine: engine})
		wantErr(t, err, domain.ErrForbidden)
	}
}

// N21: every phase of the live test has its own moment in the history.
func TestHistoryDistinguishesPhases(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	w.approve(task)
	a := w.mustClaim(ap)
	w.must(w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeApplied}))

	var accepted, started, ended, offered, decided, taken bool
	var ordered bool
	w.must(w.pool.QueryRow(ctx, `WITH e AS (SELECT
		min(at) FILTER (WHERE from_state='' AND to_state='queued') AS accepted,
		max(at) FILTER (WHERE from_state='queued' AND to_state='running') AS started,
		max(at) FILTER (WHERE from_state=to_state AND note=$2) AS ended,
		max(at) FILTER (WHERE from_state='validating' AND to_state='awaiting_approval') AS offered,
		max(at) FILTER (WHERE from_state='awaiting_approval' AND (note=$3 OR to_state='rejected')) AS decided,
		max(at) FILTER (WHERE from_state='awaiting_approval' AND to_state='applying') AS taken
		FROM task_events WHERE task_id=$1)
		SELECT accepted IS NOT NULL, started IS NOT NULL, ended IS NOT NULL, offered IS NOT NULL, decided IS NOT NULL,
			taken IS NOT NULL, accepted<started AND started<ended AND ended<offered AND offered<decided AND decided<taken
		FROM e`, task.ID, noteResultReceived, noteApproved).
		Scan(&accepted, &started, &ended, &offered, &decided, &taken, &ordered))
	if !accepted || !started || !ended || !offered || !decided || !taken || !ordered {
		t.Fatal(accepted, started, ended, offered, decided, taken, ordered)
	}
}

// N4: the decision is checked again right before the first write, and a refusal
// on the first claim returns the task for a new decision.
func TestStartChecksApprovalAtFirstWrite(t *testing.T) {
	cases := map[string]string{
		"approval expired":   `UPDATE approvals SET expires_at=now()-interval '1 second'`,
		"approver lost role": `UPDATE memberships SET role='home_reader' WHERE role='home_admin'`,
		"proposal expired":   `UPDATE proposals SET expires_at=now()-interval '1 second'`,
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
			task := w.proposed(n, "1")
			w.approve(task)
			a := w.mustClaim(ap)
			req := domain.StartRequest{LeaseID: a.LeaseID}
			w.exec(change)
			wantErr(t, w.s.Start(ctx, ap, task.ID, req), domain.ErrApprovalInvalid)
			if w.count(`SELECT count(*) FROM task_events WHERE note='první zápis povolen'`) != 0 {
				t.Fatal("a refused start is recorded as allowed")
			}
			w.must(w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeNotStarted}))
			if got := w.get("anna", task.ID); got.State != domain.StateAwaitingApproval && got.State != domain.StateExpired {
				t.Fatalf("state = %s", got.State)
			}
		})
	}
}

func TestStartNeedsTheCurrentLease(t *testing.T) {
	w := newWorld(t)
	n, ap, other := w.node("w", "simulator", "home"), w.node("ap", "applier", "home"), w.node("ap2", "applier", "home")
	task := w.proposed(n, "1")
	wantErr(t, w.s.Start(ctx, ap, task.ID, domain.StartRequest{LeaseID: "x"}), domain.ErrLeaseLost)
	w.approve(task)
	a := w.mustClaim(ap)
	req := domain.StartRequest{LeaseID: a.LeaseID}
	wantErr(t, w.s.Start(ctx, other, task.ID, req), domain.ErrLeaseLost)
	wantErr(t, w.s.Start(ctx, ap, task.ID, domain.StartRequest{LeaseID: "x"}), domain.ErrLeaseLost)
	w.must(w.s.Start(ctx, ap, task.ID, req))
	if w.count(`SELECT count(*) FROM task_events WHERE task_id=$1 AND note='první zápis povolen'
		AND from_state='applying' AND to_state='applying'`, task.ID) != 1 {
		t.Fatal("start not recorded")
	}
	w.expireLease(task.ID)
	wantErr(t, w.s.Start(ctx, ap, task.ID, req), domain.ErrLeaseLost)
}

// N21: start and end of Claude Code are recorded once each, per run.
func TestCLIPhasesAreNotedOnce(t *testing.T) {
	w := newWorld(t)
	n := w.node("w", "simulator", "home")
	task := w.haTask("1")
	a := w.mustClaim(n)
	beat := func(lease, phase string) {
		_, err := w.s.Heartbeat(ctx, n, task.ID, domain.HeartbeatRequest{LeaseID: lease, Phase: phase})
		w.must(err)
	}
	count := func(note string) int {
		return w.count(`SELECT count(*) FROM task_events WHERE task_id=$1 AND note=$2 AND from_state=to_state`, task.ID, note)
	}
	for _, phase := range []string{"cli_started", "cli_started", "cli_finished", "cli_started", "cli_finished"} {
		beat(a.LeaseID, phase)
	}
	w.state(task.ID, domain.StateRunning)
	if count("Claude Code spuštěn") != 1 || count("Claude Code skončil") != 1 {
		t.Fatalf("started %d, finished %d", count("Claude Code spuštěn"), count("Claude Code skončil"))
	}
	w.expireLease(task.ID)
	b := w.mustClaim(n)
	beat(b.LeaseID, "cli_started")
	if count("Claude Code spuštěn") != 2 {
		t.Fatal("a new run is not recorded")
	}
}

// The base may change while the Hub is being asked: the report is still taken.
func TestBaseChangedAfterAllowedStart(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	w.approve(task)
	a := w.mustClaim(ap)
	w.must(w.s.Start(ctx, ap, task.ID, domain.StartRequest{LeaseID: a.LeaseID}))
	w.must(w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeBaseChanged}))
	if got := w.get("anna", task.ID); got.State == domain.StateApplying {
		t.Fatalf("state = %s", got.State)
	}
}
