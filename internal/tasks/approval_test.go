package tasks

import (
	"strings"
	"sync"
	"testing"

	"familyhub/internal/domain"
)

func TestProposalValidation(t *testing.T) {
	w := newWorld(t)
	n := w.node("a", "simulator", "home")
	file := func(p, after string) []domain.FileChange {
		return []domain.FileChange{{Path: p, Before: ptr("a: 1\n"), After: ptr(after)}}
	}
	bad := map[string][]domain.FileChange{
		"absolute":   file("/etc/x.yaml", "a: 2"),
		"dotdot":     file("../x.yaml", "a: 2"),
		"unclean":    file("a//x.yaml", "a: 2"),
		"backslash":  file(`a\x.yaml`, "a: 2"),
		"secrets":    file("packages/secrets.yaml", "a: 2"),
		"storage":    file(".storage/auth.yaml", "a: 2"),
		"hidden":     file(".hidden.yaml", "a: 2"),
		"extension":  file("x.sh", "a: 2"),
		"duplicate":  append(file("x.yaml", "a: 2"), file("x.yaml", "a: 3")...),
		"no change":  file("x.yaml", "a: 1\n"),
		"nothing":    {{Path: "x.yaml"}},
		"empty":      nil,
		"too large":  file("x.yaml", strings.Repeat("a", domain.MaxProposalBytes)),
		"NUL":        file("x.yaml", "a\x00"),
		"password":   file("x.yaml", "mqtt:\n  password: hunter2secret\n"),
		"api key":    file("x.yaml", "- api_key: \"abcd1234abcd\"\n"),
		"privatekey": file("x.yaml", "k: |\n  -----BEGIN RSA PRIVATE"+" KEY-----\n"),
		"url":        file("x.yaml", "url: rtsp://admin:pass@10.0.0.2/x\n"),
	}
	try := func(name string, res func(lease string) domain.WorkResult) string {
		task := w.haTask(name)
		a := w.mustClaim(n)
		w.must(w.s.Complete(ctx, n, task.ID, res(a.LeaseID)))
		return task.ID
	}
	for name, files := range bad {
		id := try(name, func(l string) domain.WorkResult { return proposal(l, files) })
		got := w.get("anna", id)
		if got.State != domain.StateFailed || got.ErrorCode != "validation_failed" || got.Proposal != nil {
			t.Errorf("%s: %s %s %v", name, got.State, got.ErrorCode, got.Proposal)
		}
		if strings.Contains(got.ErrorMessage, "hunter2") {
			t.Error("secret quoted in error")
		}
	}
	for name, v := range map[string]*domain.Validation{
		"not ok": {OK: false}, "missing": nil, "failed check": {OK: true, Checks: []domain.Check{{Name: "c"}}},
	} {
		id := try("v"+name, func(l string) domain.WorkResult {
			r := proposal(l, goodFiles())
			r.Validation = v
			return r
		})
		w.state(id, domain.StateFailed)
	}
	// References to secrets are fine.
	id := try("ref", func(l string) domain.WorkResult {
		return proposal(l, file("x.yaml", "password: !secret mqtt\ntoken: \"{{ states('x') }}\"\n"))
	})
	w.state(id, domain.StateAwaitingApproval)
}

func TestApproveAndApply(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	p := task.Proposal
	if task.State != domain.StateAwaitingApproval || p.Status != "open" || p.Revision != 1 ||
		p.Fingerprint != domain.Fingerprint(task.ID, goodFiles()) || p.BaseRevision != domain.BaseRevision(goodFiles()) ||
		!strings.Contains(p.Diff, "-delay: 10\n+delay: 20\n") || len(p.Files) != 1 || !strings.HasPrefix(task.ApprovalPath, "/approve/"+p.ID+".") {
		t.Fatalf("%+v %+v", task, p)
	}
	// Without a decision nothing is deployable.
	if w.claim(ap) != nil {
		t.Fatal("deployed without approval")
	}

	reader := w.get("petr", task.ID)
	if reader.ApprovalPath != "" || reader.Proposal.Diff != "" || reader.Proposal.Files != nil || reader.Result.Diff != "" {
		t.Fatalf("reader sees too much: %+v %+v", reader, reader.Proposal)
	}

	token := strings.TrimPrefix(task.ApprovalPath, "/approve/")
	gotTask, gotP, err := w.s.ProposalByApprovalToken(ctx, w.session("anna"), token)
	w.must(err)
	if gotTask.ID != task.ID || gotP.ID != p.ID || gotP.Status != "open" {
		t.Fatal("wrong proposal")
	}
	w.state(task.ID, domain.StateAwaitingApproval) // opening the link approves nothing
	_, _, err = w.s.ProposalByApprovalToken(ctx, w.pat("anna"), token)
	wantErr(t, err, domain.ErrForbidden)
	_, _, err = w.s.ProposalByApprovalToken(ctx, w.session("petr"), token)
	wantErr(t, err, domain.ErrForbidden)
	_, _, err = w.s.ProposalByApprovalToken(ctx, w.session("eva"), token)
	wantErr(t, err, domain.ErrNotFound)
	for _, bad := range []string{p.ID, p.ID + ".AAAA", token + "A", token[:len(token)-2], ""} {
		_, _, err = w.s.ProposalByApprovalToken(ctx, w.session("anna"), bad)
		wantErr(t, err, domain.ErrNotFound)
	}

	_, err = w.s.Decide(ctx, w.pat("anna"), p.ID, p.Fingerprint, true)
	wantErr(t, err, domain.ErrForbidden)
	_, err = w.s.Decide(ctx, w.as("anna", domain.ConnOAuth), p.ID, p.Fingerprint, true)
	wantErr(t, err, domain.ErrForbidden)
	_, err = w.s.Decide(ctx, w.session("petr"), p.ID, p.Fingerprint, true)
	wantErr(t, err, domain.ErrForbidden)
	_, err = w.s.Decide(ctx, w.session("eva"), p.ID, p.Fingerprint, true)
	wantErr(t, err, domain.ErrNotFound)
	_, err = w.s.Decide(ctx, w.session("anna"), p.ID, "deadbeef", true)
	wantErr(t, err, domain.ErrStateConflict)

	var wg sync.WaitGroup
	for range 4 { // double click
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := w.s.Decide(ctx, w.session("anna"), p.ID, p.Fingerprint, true); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if w.count(`SELECT count(*) FROM approvals`) != 1 {
		t.Fatal("duplicate approval")
	}
	_, err = w.s.Decide(ctx, w.session("anna"), p.ID, p.Fingerprint, false)
	wantErr(t, err, domain.ErrStateConflict)
	if w.claim(n) != nil {
		t.Fatal("a proposing node got a deployment")
	}

	a := w.mustClaim(ap)
	if a.Operation != domain.OpApply || a.Plan == nil || a.Plan.Reconcile || a.Plan.Fingerprint != p.Fingerprint ||
		len(a.Plan.Files) != 1 {
		t.Fatalf("%+v", a)
	}
	if w.claim(ap) != nil {
		t.Fatal("approval reused")
	}
	_, err = w.s.Cancel(ctx, w.pat("anna"), task.ID)
	wantErr(t, err, domain.ErrStateConflict)
	_, err = w.s.Heartbeat(ctx, ap, task.ID, domain.HeartbeatRequest{LeaseID: a.LeaseID})
	w.must(err)
	res := domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeApplied, Summary: "nasazeno"}
	w.must(w.s.Complete(ctx, ap, task.ID, res))
	w.must(w.s.Complete(ctx, ap, task.ID, res))
	got := w.get("anna", task.ID)
	if got.State != domain.StateVerified || got.Proposal.Status != "applied" || got.Result.Diff == "" || got.ApprovalPath != "" {
		t.Fatalf("%+v", got)
	}
	_, err = w.s.Decide(ctx, w.session("anna"), p.ID, p.Fingerprint, true)
	w.must(err)
	if w.claim(ap) != nil {
		t.Fatal("applied twice")
	}
	if w.count(`SELECT count(*) FROM audit WHERE operation='task.approve' AND outcome='ok'`) != 1 ||
		w.count(`SELECT count(*) FROM audit WHERE outcome='forbidden'`) == 0 {
		t.Fatal("audit")
	}
}

func TestReject(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	for range 2 {
		got, err := w.s.Decide(ctx, w.session("anna"), task.Proposal.ID, task.Proposal.Fingerprint, false)
		w.must(err)
		if got.State != domain.StateRejected {
			t.Fatal(got.State)
		}
	}
	_, err := w.s.Decide(ctx, w.session("anna"), task.Proposal.ID, task.Proposal.Fingerprint, true)
	wantErr(t, err, domain.ErrStateConflict)
	if w.claim(ap) != nil {
		t.Fatal("rejected proposal deployed")
	}
}

// Every way an approval stops being valid between the click and the pickup.
// eva approves, so that losing her rights leaves the requester (anna) intact.
func TestInvalidApprovalNeverDeploys(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(w *world, task domain.Task)
		state  domain.TaskState
		status string
	}{
		{"content changed", func(w *world, task domain.Task) {
			w.exec(`UPDATE proposals SET files=jsonb_set(files,'{0,after}','"delay: 999\n"') WHERE id=$1`, task.Proposal.ID)
		}, domain.StateAwaitingApproval, "open"},
		{"fingerprint changed", func(w *world, task domain.Task) {
			w.exec(`UPDATE proposals SET fingerprint='x' WHERE id=$1`, task.Proposal.ID)
		}, domain.StateAwaitingApproval, "open"},
		{"approval expired", func(w *world, _ domain.Task) {
			w.exec(`UPDATE approvals SET expires_at=now()-interval '1 second'`)
		}, domain.StateAwaitingApproval, "open"},
		{"role removed", func(w *world, _ domain.Task) {
			w.exec(`UPDATE memberships SET revoked_at=now() WHERE principal_id=$1`, w.people["eva"].ID)
		}, domain.StateAwaitingApproval, "open"},
		{"role downgraded", func(w *world, _ domain.Task) {
			w.exec(`UPDATE memberships SET role='home_reader' WHERE principal_id=$1 AND role='home_admin'`, w.people["eva"].ID)
		}, domain.StateAwaitingApproval, "open"},
		{"account disabled", func(w *world, _ domain.Task) {
			w.exec(`UPDATE principals SET status='disabled' WHERE id=$1`, w.people["eva"].ID)
		}, domain.StateAwaitingApproval, "open"},
		{"proposal expired", func(w *world, _ domain.Task) {
			w.exec(`UPDATE proposals SET expires_at=now()-interval '1 second'`)
		}, domain.StateExpired, "expired"},
		{"cancelled", func(w *world, task domain.Task) {
			_, err := w.s.Cancel(ctx, w.pat("anna"), task.ID)
			w.must(err)
		}, domain.StateCancelled, "superseded"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
			w.roles["eva"]["home"] = domain.RoleHomeAdmin
			w.exec(`INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`,
				w.spaces["home"].ID, w.people["eva"].ID)
			task := w.proposed(n, "1")
			_, err := w.s.Decide(ctx, w.session("eva"), task.Proposal.ID, task.Proposal.Fingerprint, true)
			w.must(err)
			c.break_(w, task)
			if w.claim(ap) != nil {
				t.Fatal("deployed with an invalid approval")
			}
			w.state(task.ID, c.state)
			if w.count(`SELECT count(*) FROM approvals WHERE consumed_at IS NOT NULL OR invalidated_at IS NULL`) != 0 {
				t.Fatal("approval still usable")
			}
			if w.count(`SELECT count(*) FROM proposals WHERE status=$1`, c.status) != 1 {
				t.Fatal("proposal status")
			}
		})
	}
}

func TestExpiredApprovalCanBeRenewed(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	w.approve(task)
	w.exec(`UPDATE approvals SET expires_at=now()-interval '1 second'`)
	w.must(w.s.Sweep(ctx))
	if got := w.get("anna", task.ID); got.State != domain.StateAwaitingApproval || got.ApprovalPath == "" {
		t.Fatalf("%+v", got)
	}
	w.approve(task)
	w.mustClaim(ap)

	// Expired proposal cannot be decided, and Sweep expires the task.
	task = w.proposed(n, "2")
	w.exec(`UPDATE proposals SET expires_at=now()-interval '1 second' WHERE id=$1`, task.Proposal.ID)
	_, err := w.s.Decide(ctx, w.session("anna"), task.Proposal.ID, task.Proposal.Fingerprint, true)
	wantErr(t, err, domain.ErrStateConflict)
	w.must(w.s.Sweep(ctx))
	w.state(task.ID, domain.StateExpired)
}

func TestBaseChangedNeedsNewApproval(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	old := task.Proposal
	w.approve(task)
	a := w.mustClaim(ap)
	w.must(w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeBaseChanged}))
	w.state(task.ID, domain.StateQueued)
	b := w.mustClaim(n)
	w.must(w.s.Complete(ctx, n, task.ID, proposal(b.LeaseID, goodFiles())))
	got := w.get("anna", task.ID)
	if got.Proposal.Revision != 2 || got.Proposal.ID == old.ID {
		t.Fatalf("%+v", got.Proposal)
	}
	_, err := w.s.Decide(ctx, w.session("anna"), old.ID, old.Fingerprint, true)
	wantErr(t, err, domain.ErrStateConflict)
	if w.claim(ap) != nil {
		t.Fatal("old approval deployed the new proposal")
	}
}

func TestCrashDuringApply(t *testing.T) {
	w := newWorld(t)
	n, ap, ap2 := w.node("w", "simulator", "home"), w.node("ap", "applier", "home"), w.node("ap2", "applier", "home")
	task := w.proposed(n, "1")
	w.approve(task)
	first := w.mustClaim(ap)
	w.expireLease(task.ID)
	w.must(w.s.Sweep(ctx))
	w.state(task.ID, domain.StateApplying)
	second := w.mustClaim(ap2)
	if !second.Plan.Reconcile || second.Attempt != 2 {
		t.Fatalf("%+v", second)
	}
	wantErr(t, w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: first.LeaseID, Outcome: domain.OutcomeApplied}), domain.ErrLeaseLost)
	w.state(task.ID, domain.StateApplying)
	// Revoking the applier frees the task at once.
	w.must(w.s.RevokeNode(ctx, "ap2"))
	third := w.mustClaim(ap)
	if !third.Plan.Reconcile || third.Attempt != domain.MaxApplyAttempts {
		t.Fatalf("%+v", third)
	}
	w.expireLease(task.ID)
	if w.claim(ap) != nil {
		t.Fatal("claimed beyond the limit")
	}
	w.state(task.ID, domain.StateRollbackRequired)

	_, err := w.s.ResolveRollback(ctx, w.pat("anna"), task.ID, "")
	wantErr(t, err, domain.ErrForbidden)
	_, err = w.s.ResolveRollback(ctx, w.session("petr"), task.ID, "")
	wantErr(t, err, domain.ErrForbidden)
	got, err := w.s.ResolveRollback(ctx, w.session("anna"), task.ID, "obnoveno ze zálohy")
	w.must(err)
	if got.State != domain.StateFailed {
		t.Fatal(got.State)
	}

	// Sweep alone reaches the same state.
	task = w.proposed(n, "2")
	w.approve(task)
	w.mustClaim(ap)
	w.exec(`UPDATE tasks SET apply_attempts=$2 WHERE id=$1`, task.ID, domain.MaxApplyAttempts)
	w.expireLease(task.ID)
	w.must(w.s.Sweep(ctx))
	w.state(task.ID, domain.StateRollbackRequired)
}

func TestApplyFailureOutcomes(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	for outcome, want := range map[domain.Outcome]domain.TaskState{
		domain.OutcomeFailed:           domain.StateFailed,
		domain.OutcomeRolledBack:       domain.StateFailed,
		domain.OutcomeRollbackRequired: domain.StateRollbackRequired,
	} {
		task := w.proposed(n, string(outcome))
		w.approve(task)
		a := w.mustClaim(ap)
		wantErr(t, w.s.Complete(ctx, ap, task.ID, proposal(a.LeaseID, goodFiles())), domain.ErrInvalid)
		w.must(w.s.Complete(ctx, ap, task.ID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: outcome}))
		got := w.get("anna", task.ID)
		if got.State != want || got.Result.RolledBack != (outcome == domain.OutcomeRolledBack) || got.ErrorCode == "" {
			t.Fatalf("%s: %+v %+v", outcome, got, got.Result)
		}
	}
}
