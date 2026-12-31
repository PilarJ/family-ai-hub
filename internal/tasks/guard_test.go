package tasks

import (
	"strings"
	"testing"

	"familyhub/internal/domain"

	"github.com/jackc/pgx/v5"
)

func TestNodeActionsAreAuditedByNodeID(t *testing.T) {
	w := newWorld(t)
	n := w.node("w", "simulator", "home")
	w.proposed(n, "1")
	for _, op := range []string{"task.claim", "task.result"} {
		if w.count(`SELECT count(*) FROM audit WHERE operation=$1 AND node_id=$2 AND principal_id IS NULL`, op, n.ID) != 1 {
			t.Errorf("%s not attributed to the node", op)
		}
	}
}

func TestRequesterWithoutRightsGetsNoWork(t *testing.T) {
	losses := map[string]string{
		"disabled":   `UPDATE principals SET status='disabled' WHERE id=$1`,
		"revoked":    `UPDATE principals SET revoked_at=now() WHERE id=$1`,
		"membership": `UPDATE memberships SET revoked_at=now() WHERE principal_id=$1`,
		"read only":  `UPDATE memberships SET role='home_reader' WHERE principal_id=$1 AND role='home_admin'`,
	}
	for name, loss := range losses {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			// eva administers the home too, so the approver stays valid.
			w.roles["eva"]["home"] = domain.RoleHomeAdmin
			w.exec(`INSERT INTO memberships(space_id,principal_id,role) VALUES($1,$2,'home_admin')`,
				w.spaces["home"].ID, w.people["eva"].ID)
			n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")

			approved := w.proposed(n, "approved")
			_, err := w.s.Decide(ctx, w.session("eva"), approved.Proposal.ID, approved.Proposal.Fingerprint, true)
			w.must(err)
			running := w.haTask("running")
			w.mustClaim(n)
			w.expireLease(running.ID)
			queued := w.haTask("queued")

			w.exec(loss, w.people["anna"].ID)
			if w.claim(n) != nil || w.claim(ap) != nil {
				t.Fatal("work handed out")
			}
			for _, id := range []string{approved.ID, running.ID, queued.ID} {
				w.state(id, domain.StateCancelled)
				if w.count(`SELECT count(*) FROM task_events WHERE task_id=$1 AND note='zadavatel ztratil oprávnění'`, id) != 1 {
					t.Error("missing note")
				}
			}
			if w.count(`SELECT count(*) FROM approvals WHERE consumed_at IS NOT NULL OR invalidated_at IS NULL`) != 0 {
				t.Fatal("approval still usable")
			}
		})
	}
}

// A started deployment can always be inspected, but not necessarily begun.
func TestReconcileDoesNotDependOnRequester(t *testing.T) {
	w := newWorld(t)
	n, ap := w.node("w", "simulator", "home"), w.node("ap", "applier", "home")
	task := w.proposed(n, "1")
	w.approve(task)
	w.mustClaim(ap)
	w.expireLease(task.ID)
	w.exec(`UPDATE principals SET status='disabled' WHERE id=$1`, w.people["anna"].ID)
	// anna is also the approver, so nothing new may be written for her.
	if a := w.mustClaim(ap); !a.Plan.Reconcile || a.Plan.MayStart {
		t.Fatalf("%+v", a)
	}
}

func TestSecretsInCodeResultAreNotStored(t *testing.T) {
	w := newWorld(t)
	n := w.node("studio", "studio", "code", func(n *domain.Node) { n.Projects = []string{"eshop"} })
	w.grantProject("anna", "eshop")
	cases := map[string]domain.WorkResult{
		"diff assignment": {Diff: "--- a/c.go\n+++ b/c.go\n+password = \"Skutecne-heslo-1\"\n"},
		"diff key":        {Diff: "+-----BEGIN PRIVATE" + " KEY-----\n"},
		"test output":     {Tests: &domain.TestReport{Output: "using ghp_abcdefghijklmnopqrstuvwxyz0123456789"}},
		"clean":           {Diff: "+delay: 20\n", Tests: &domain.TestReport{Output: "ok"}},
	}
	for name, res := range cases {
		in := input(domain.TaskCodePropose, "private", name)
		in.Project = "eshop"
		task := w.create("anna", in)
		a := w.mustClaim(n)
		res.LeaseID, res.Outcome, res.Summary = a.LeaseID, domain.OutcomeCompleted, "hotovo"
		w.must(w.s.Complete(ctx, n, task.ID, res))
		got := w.get("anna", task.ID)
		if name == "clean" {
			if got.State != domain.StateVerified || got.Result == nil {
				t.Errorf("clean result refused: %+v", got)
			}
			continue
		}
		if got.State != domain.StateFailed || got.ErrorCode != "secret_detected" || got.Result != nil {
			t.Errorf("%s: %s %s %+v", name, got.State, got.ErrorCode, got.Result)
		}
		if strings.Contains(got.ErrorMessage, "hunter2") {
			t.Error("secret quoted")
		}
	}
}

func TestDiffCredentialRule(t *testing.T) {
	pass := []string{
		`+	token := r.Header.Get("X")`, `+password = input()`, `+password = "short"`,
		`+password = "example-password"`, `+api_key = "CHANGEME-please"`, `+token: "xxxxxxxxxxxx"`,
		`+password = "${DB_PASSWORD}"`, `+token = "{{ states('x') }}"`,
		`-password = "Skutecne-heslo-1"`, ` password = "Skutecne-heslo-1"`,
	}
	refuse := []string{
		`+password = "Skutecne-heslo-1"`, `+	apiKey := "a1b2c3d4e5f6"`, `+var token string = "a1b2c3d4e5f6"`,
		`+const password: string = 'Skutecne-heslo-1'`, `+  "client_secret": "a1b2c3d4e5f6",`,
		`+-----BEGIN PRIVATE` + ` KEY-----`, `+x = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"`,
	}
	for _, d := range pass {
		if diffContainsCredential(d) {
			t.Errorf("refused %q", d)
		}
	}
	for _, d := range refuse {
		if !diffContainsCredential(d) {
			t.Errorf("accepted %q", d)
		}
	}
	// Home Assistant configuration stays strict: unquoted values count.
	if !containsCredential("password: hunter2secret\n") {
		t.Error("YAML rule was weakened")
	}
}

// The claim query must use the partial index, also as a generic plan.
func TestClaimUsesIndex(t *testing.T) {
	w := newWorld(t)
	w.exec(`INSERT INTO tasks(space_id,requester_id,type,queue,target,instruction,state,idempotency_key,request_hash,deadline)
		SELECT $1,$2,$3,'home','home','x', CASE WHEN g%200=0 THEN 'queued' ELSE 'verified' END, g::text, ''::bytea, now()+interval '1 hour'
		FROM generate_series(1,20000) g`, w.spaces["home"].ID, w.people["anna"].ID, domain.TaskHAPropose)
	w.exec(`ANALYZE tasks`)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		var plan []string
		w.must(pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode="+mode); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "PREPARE claim(text[],text[],bool,bool,bool,text[]) AS "+candidateSQL); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, "EXPLAIN EXECUTE claim('{home}','{}',true,true,false,'{ha.propose_change}')", pgx.QueryExecModeSimpleProtocol)
			if err != nil {
				return err
			}
			if plan, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "DEALLOCATE claim")
			return err
		}))
		text := strings.Join(plan, "\n")
		t.Log(mode + "\n" + text)
		if !strings.Contains(text, "tasks_claim") {
			t.Errorf("%s does not use tasks_claim", mode)
		}
	}
}

func TestProgramOutputCredentialRule(t *testing.T) {
	for text, want := range map[string]bool{
		"FAIL token: expired":                  false,
		"password: required field is empty":    false,
		`config password = "Skutecne-heslo-1"`: true,
		"-----BEGIN PRIVATE" + " KEY-----":     true,
	} {
		if got := codeContainsCredential(text); got != want {
			t.Errorf("%q: got %v, want %v", text, got, want)
		}
	}
}

func TestWorkerTextFieldsAreScanned(t *testing.T) {
	key := "-----BEGIN PRIVATE" + " KEY-----"
	in := domain.WorkResult{Summary: key, ErrorMessage: `password = "Skutecne-heslo-1"`, ErrorCode: "worker_failed",
		Validation: &domain.Validation{Checks: []domain.Check{{Name: "syntaxe", Detail: key}}}}
	out := redactProse(in)
	if out.Summary != redacted || out.ErrorMessage != redacted || out.Validation.Checks[0].Detail != redacted {
		t.Fatalf("not redacted: %+v", out)
	}
	if out.ErrorCode != "worker_failed" || in.Validation.Checks[0].Detail != key {
		t.Fatal("ordinary text changed or the input was mutated")
	}
	for raw, want := range map[string]bool{
		`{"a":["-----BEGIN\u0020PRIVATE KEY-----"]}`: true,
		`{"api_key":"0123456789abcdef"}`:             true,
		`{"note":"token expired","n":1}`:             false,
	} {
		if got := jsonContainsCredential([]byte(raw)); got != want {
			t.Errorf("%s: got %v", raw, got)
		}
	}
	if !diffContainsCredential(" " + key + "\n+x") {
		t.Error("known key in a context line passed")
	}
}

func TestSecretInProposalTestReportIsNotStored(t *testing.T) {
	w := newWorld(t)
	n := w.node("w", "simulator", "home")
	task := w.haTask("1")
	a := w.mustClaim(n)
	res := proposal(a.LeaseID, goodFiles())
	res.Tests = &domain.TestReport{Output: "using ghp_abcdefghijklmnopqrstuvwxyz0123456789"}
	w.must(w.s.Complete(ctx, n, task.ID, res))
	got := w.get("anna", task.ID)
	if got.State != domain.StateFailed || got.ErrorCode != "secret_detected" || got.Result != nil || got.Proposal != nil {
		t.Fatalf("%+v", got)
	}
}
