package tasks

import (
	"testing"

	"familyhub/internal/domain"
)

// A result the worker marked as simulated marks the task for good, although the
// installation is not a demo.
func TestSimulatedResultMarksTaskAndResult(t *testing.T) {
	w := newWorld(t)
	n := w.node("w", "simulator", "text")
	task := w.create("anna", input(domain.TaskTextSummarize, "family", "1"))
	a := w.mustClaim(n)
	res := domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeCompleted, Summary: "x", Demo: true}
	w.must(w.s.Complete(ctx, n, task.ID, res))
	w.must(w.s.Complete(ctx, n, task.ID, res)) // identical redelivery
	other := res
	other.Demo = false
	wantErr(t, w.s.Complete(ctx, n, task.ID, other), domain.ErrLeaseLost)
	again, created, err := w.s.Create(ctx, w.pat("anna"), input(domain.TaskTextSummarize, "family", "1"))
	w.must(err)
	for name, got := range map[string]domain.Task{"get": w.get("anna", task.ID), "repeat": again} {
		if created || !got.Demo || got.Result == nil || !got.Result.Demo {
			t.Errorf("%s: created %v, demo %v, result %+v", name, created, got.Demo, got.Result)
		}
	}
}

// The mark of either step survives the other one, in both directions.
func TestSimulatedMarkOfProposalAndDeployment(t *testing.T) {
	for name, c := range map[string]struct{ propose, apply bool }{
		"simulated proposal": {true, false}, "simulated deployment": {false, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			n := w.node("w", "simulator", "home")
			applier := w.node("a", "applier", "home")
			task := w.haTask("1")
			a := w.mustClaim(n)
			res := proposal(a.LeaseID, goodFiles())
			res.Demo = c.propose
			w.must(w.s.Complete(ctx, n, task.ID, res))
			w.approve(w.get("anna", task.ID))
			a = w.mustClaim(applier)
			w.must(w.s.Start(ctx, applier, task.ID, domain.StartRequest{LeaseID: a.LeaseID}))
			w.must(w.s.Complete(ctx, applier, task.ID,
				domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeApplied, Demo: c.apply}))
			got := w.get("anna", task.ID)
			if got.State != domain.StateVerified || !got.Demo || got.Result == nil || !got.Result.Demo {
				t.Errorf("%s: demo %v, result %+v", got.State, got.Demo, got.Result)
			}
		})
	}
}
