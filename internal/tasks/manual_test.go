package tasks

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
)

const manualDiff = "--- a/automations.yaml\n+++ b/automations.yaml\n@@ -1 +1 @@\n-delay: 10\n+delay: 20\n"

const manualReason = `automatické nasazení: cíl "climate.obyvak" není na seznamu`

func manualResult(lease, diff string) domain.WorkResult {
	return domain.WorkResult{LeaseID: lease, Outcome: domain.OutcomeCompleted, Summary: "delší prodleva",
		Validation: &domain.Validation{Checks: []domain.Check{{Name: "automatické nasazení", Detail: manualReason}}},
		Diff:       diff, ManualDeploy: manualReason}
}

// A change the applier may not deploy is a finished proposal, clearly marked as
// not deployed, that nobody can approve.
func TestManualDeploy(t *testing.T) {
	w := newWorld(t)
	bridge := w.node("bridge", "simulator", "home")
	applier := w.node("applier", "applier", "home")
	task := w.haTask("manual")
	a := w.mustClaim(bridge)
	long := manualDiff + strings.Repeat("+# řádek\n", 1000) // well over an error message
	w.must(w.s.Complete(ctx, bridge, a.TaskID, manualResult(a.LeaseID, long)))

	got := w.get("anna", task.ID)
	if got.State != domain.StateManualDeploy || !got.State.Terminal() || got.FinishedAt == nil {
		t.Fatalf("state %s", got.State)
	}
	if got.Result == nil || got.Result.Diff != long || got.Result.ManualDeploy != manualReason ||
		got.Result.Summary != "delší prodleva" || got.ErrorCode != "" {
		t.Fatalf("result %+v, error %q", got.Result, got.ErrorCode)
	}
	for _, part := range []string{"NENASAZENO", "nasaďte ručně", "climate.obyvak"} {
		if !strings.Contains(got.StateNote, part) {
			t.Fatalf("state note %q lacks %q", got.StateNote, part)
		}
	}
	page, err := w.s.List(ctx, w.pat("anna"), domain.TaskQuery{State: string(domain.StateManualDeploy)})
	w.must(err)
	if len(page.Items) != 1 || !strings.Contains(page.Items[0].StateNote, "NENASAZENO") {
		t.Fatalf("list %+v", page.Items)
	}
	if got.Proposal != nil || got.ApprovalPath != "" || w.count(`SELECT count(*) FROM proposals`) != 0 {
		t.Fatal("a manual change must not be approvable")
	}
	if w.claim(applier) != nil {
		t.Fatal("the applier got a manual change")
	}
}

// After a changed base the older proposal must not be shown as the result.
func TestManualDeployHidesOlderProposal(t *testing.T) {
	w := newWorld(t)
	bridge := w.node("bridge", "simulator", "home")
	applier := w.node("applier", "applier", "home")
	task := w.proposed(bridge, "rebase")
	w.approve(task)
	a := w.mustClaim(applier)
	w.must(w.s.Complete(ctx, applier, a.TaskID, domain.WorkResult{LeaseID: a.LeaseID, Outcome: domain.OutcomeBaseChanged}))
	a = w.mustClaim(bridge)
	w.must(w.s.Complete(ctx, bridge, a.TaskID, manualResult(a.LeaseID, manualDiff)))
	if got := w.get("anna", task.ID); got.State != domain.StateManualDeploy || got.Proposal != nil {
		t.Fatalf("state %s, proposal %+v", got.State, got.Proposal)
	}
}

func TestManualDeployRefused(t *testing.T) {
	w := newWorld(t)
	bridge := w.node("bridge", "simulator", "home")
	cases := []struct {
		name string
		edit func(*domain.WorkResult)
		code string // of the failed task; "" = the delivery itself is refused
	}{
		{"without the mark", func(r *domain.WorkResult) { r.ManualDeploy = "" }, ""},
		{"with files", func(r *domain.WorkResult) { r.Files = goodFiles() }, ""},
		{"without a diff", func(r *domain.WorkResult) { r.Diff = "" }, "validation_failed"},
		{"too large", func(r *domain.WorkResult) { r.Diff = "+" + strings.Repeat("a", domain.MaxProposalBytes) }, "validation_failed"},
		{"token in the diff", func(r *domain.WorkResult) { r.Diff += "+  key: sk-abcdefghijklmnopqrstuvwxyz\n" }, "secret_detected"},
		{"plain YAML password", func(r *domain.WorkResult) { r.Diff += "+  password: hunter22\n" }, "secret_detected"},
		{"password in context", func(r *domain.WorkResult) { r.Diff += "   password: hunter22\n" }, "secret_detected"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			task := w.haTask(c.name)
			a := w.mustClaim(bridge)
			res := manualResult(a.LeaseID, manualDiff)
			c.edit(&res)
			err := w.s.Complete(ctx, bridge, a.TaskID, res)
			if c.code == "" {
				wantErr(t, err, domain.ErrInvalid)
				w.state(task.ID, domain.StateRunning)
				w.exec(`UPDATE tasks SET state='cancelled', lease_id=NULL, lease_until=NULL WHERE id=$1`, task.ID)
				return
			}
			w.must(err)
			got := w.get("anna", task.ID)
			if got.State != domain.StateFailed || got.ErrorCode != c.code || got.Result != nil {
				t.Fatalf("%s %s %+v", got.State, got.ErrorCode, got.Result)
			}
		})
	}
}

// The mark belongs to Home Assistant changes only.
func TestManualDeployOnlyHomeAssistant(t *testing.T) {
	w := newWorld(t)
	node := w.node("sim", "simulator", "text")
	w.create("anna", input(domain.TaskTextSummarize, "home", "text"))
	a := w.mustClaim(node)
	wantErr(t, w.s.Complete(ctx, node, a.TaskID, manualResult(a.LeaseID, manualDiff)), domain.ErrInvalid)
}
