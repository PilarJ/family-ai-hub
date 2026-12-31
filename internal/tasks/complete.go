package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const (
	maxSummaryBytes = 8 << 10
	maxOutputBytes  = 64 << 10
)

func (s *Service) Complete(ctx context.Context, n *domain.Node, taskID string, res domain.WorkResult) error {
	raw, err := json.Marshal(res)
	if err != nil {
		return domain.ErrInvalid
	}
	return s.tx(ctx, func(tx pgx.Tx) error {
		node, err := lockNode(ctx, tx, n)
		if err != nil {
			return err
		}
		t, err := lockTask(ctx, tx, taskID)
		if errors.Is(err, domain.ErrNotFound) {
			return domain.ErrLeaseLost
		}
		if err != nil {
			return err
		}
		if !uuidRe.MatchString(res.LeaseID) {
			return domain.ErrLeaseLost
		}
		// The node is part of the hash: only the original sender can repeat.
		sum := sha256.Sum256(append([]byte(node.ID+"\n"), raw...))
		res := redactProse(res)
		if t.LastLease == res.LeaseID && slices.Equal(t.LastHash, sum[:]) {
			return nil
		}
		now, err := dbNow(ctx, tx)
		if err != nil {
			return err
		}
		working := t.State == domain.StateRunning || t.State == domain.StateValidating
		if (!working && t.State != domain.StateApplying) || t.LeaseID != res.LeaseID || t.LeaseNode != node.ID ||
			t.LeaseUntil == nil || !t.LeaseUntil.After(now) {
			return domain.ErrLeaseLost
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET lease_id=NULL, lease_until=NULL, last_lease_id=$2,
			last_result_hash=$3, updated_at=$4, demo=demo OR $5 WHERE id=$1`, t.ID, res.LeaseID, sum[:], now, res.Demo); err != nil {
			return err
		}
		t.Demo = t.Demo || res.Demo // the worker can mark, never clear
		switch {
		case t.State == domain.StateApplying:
			err = completeApply(ctx, tx, t, res)
		case !t.Deadline.After(now):
			err = expireTask(ctx, tx, t, i18n.T("vypršel termín"))
		default:
			if err = note(ctx, tx, t, noteResultReceived); err == nil {
				err = completePropose(ctx, tx, t, res)
			}
		}
		if err != nil {
			return err
		}
		return audit.WriteNode(ctx, tx, node.ID, "task.result", "task", t.ID, "ok")
	})
}

func failTask(ctx context.Context, tx pgx.Tx, t *taskRow, code, message, why string) error {
	if err := setError(ctx, tx, t.ID, code, message); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateFailed, why)
}

func saveResult(ctx context.Context, tx pgx.Tx, taskID string, r domain.TaskResult) error {
	_, err := tx.Exec(ctx, `UPDATE tasks SET result=$2, error_code='', error_message='' WHERE id=$1`, taskID, mustJSON(r))
	return err
}

// proposeResult builds the stored result of a finished piece of work.
func proposeResult(ctx context.Context, tx pgx.Tx, t *taskRow, res domain.WorkResult) (domain.TaskResult, error) {
	r := domain.TaskResult{Summary: clean(res.Summary, maxSummaryBytes), Demo: t.Demo, Timing: &domain.Timing{}}
	if res.Tests != nil {
		r.Tests = &domain.TestReport{Command: clean(res.Tests.Command, 1000), ExitCode: res.Tests.ExitCode,
			Output: clean(res.Tests.Output, maxOutputBytes)}
	}
	var queuedMS, runMS float64
	err := tx.QueryRow(ctx, `SELECT extract(epoch FROM (t.started_at - t.created_at))*1000,
		extract(epoch FROM (clock_timestamp() - (SELECT max(at) FROM task_events
			WHERE task_id=t.id AND to_state='running' AND from_state='queued')))*1000
		FROM tasks t WHERE t.id=$1`, t.ID).Scan(&queuedMS, &runMS)
	r.Timing.QueuedMS, r.Timing.RunMS = max(int64(queuedMS), 0), max(int64(runMS), 0)
	return r, err
}

func completePropose(ctx context.Context, tx pgx.Tx, t *taskRow, res domain.WorkResult) error {
	typ := domain.TaskTypeOf(t.Type)
	// Every path that stores worker output goes through this one check.
	stored := res.Outcome == domain.OutcomeCompleted || res.Outcome == domain.OutcomeProposal
	if stored && (diffContainsCredential(res.Diff) || jsonContainsCredential(res.Output) ||
		(res.Tests != nil && (codeContainsCredential(res.Tests.Output) || codeContainsCredential(res.Tests.Command)))) {
		return failTask(ctx, tx, t, "secret_detected",
			i18n.T("Výsledek obsahuje něco, co vypadá jako přihlašovací údaj, proto nebyl uložen."), i18n.T("výsledek odmítnut"))
	}
	switch res.Outcome {
	case domain.OutcomeRetry:
		// A graceful hand-back does not cost an attempt.
		if _, err := tx.Exec(ctx, `UPDATE tasks SET attempts=greatest(attempts-1,0) WHERE id=$1`, t.ID); err != nil {
			return err
		}
		return transition(ctx, tx, t, domain.StateQueued, i18n.T("uzel úkol vrátil do fronty"))

	case domain.OutcomeFailed:
		code := res.ErrorCode
		if code == "" {
			code = "worker_failed"
		}
		return failTask(ctx, tx, t, code, res.ErrorMessage, i18n.T("pracovní uzel nahlásil chybu"))

	case domain.OutcomeCompleted:
		if t.Type == domain.TaskHAPropose && res.ManualDeploy != "" && len(res.Files) == 0 {
			return manualDeploy(ctx, tx, t, res)
		}
		if typ.NeedsApproval || res.ManualDeploy != "" {
			return domain.ErrInvalid.WithMessage(i18n.T("Tento typ úkolu vyžaduje návrh změny."))
		}
		if len(res.Diff) > domain.MaxProposalBytes || len(res.Output) > maxOutputBytes ||
			(len(res.Output) > 0 && (!json.Valid(res.Output) || strings.Contains(string(res.Output), `\u0000`))) {
			return failTask(ctx, tx, t, "validation_failed", i18n.T("Výsledek je příliš velký nebo poškozený."), i18n.T("výsledek odmítnut"))
		}
		r, err := proposeResult(ctx, tx, t, res)
		if err != nil {
			return err
		}
		r.Diff, r.Output = clean(res.Diff, domain.MaxProposalBytes), res.Output
		if err := saveResult(ctx, tx, t.ID, r); err != nil {
			return err
		}
		if err := enterValidating(ctx, tx, t); err != nil {
			return err
		}
		return transition(ctx, tx, t, domain.StateVerified, i18n.T("dokončeno"))

	case domain.OutcomeProposal:
		if !typ.NeedsApproval {
			return domain.ErrInvalid.WithMessage(i18n.T("Tento typ úkolu návrh změny nepřijímá."))
		}
		return propose(ctx, tx, t, res)
	}
	return domain.ErrInvalid.WithMessage(i18n.T("Neplatný výsledek pro tuto operaci."))
}

// manualDeploy finishes a change that may not be deployed automatically. No
// proposal is stored, so there is nothing to approve or to apply.
func manualDeploy(ctx context.Context, tx pgx.Tx, t *taskRow, res domain.WorkResult) error {
	if err := enterValidating(ctx, tx, t); err != nil {
		return err
	}
	if res.Diff == "" || len(res.Diff) > domain.MaxProposalBytes {
		return failTask(ctx, tx, t, "validation_failed", i18n.T("Návrh je prázdný nebo příliš velký."), i18n.T("výsledek odmítnut"))
	}
	// Home Assistant files keep the strict rule that proposals are held to.
	if containsCredential(diffContent(res.Diff)) {
		return failTask(ctx, tx, t, "secret_detected",
			i18n.T("Výsledek obsahuje něco, co vypadá jako přihlašovací údaj, proto nebyl uložen."), i18n.T("výsledek odmítnut"))
	}
	r, err := proposeResult(ctx, tx, t, res)
	if err != nil {
		return err
	}
	r.Diff, r.ManualDeploy = clean(res.Diff, domain.MaxProposalBytes), clean(res.ManualDeploy, 2000)
	if err := closeProposals(ctx, tx, t.ID, "superseded"); err != nil {
		return err
	}
	if err := saveResult(ctx, tx, t.ID, r); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateManualDeploy, i18n.T("návrh hotov, nenasazeno, nasaďte ručně"))
}

func enterValidating(ctx context.Context, tx pgx.Tx, t *taskRow) error {
	if t.State != domain.StateRunning {
		return nil
	}
	return transition(ctx, tx, t, domain.StateValidating, i18n.T("probíhá kontrola"))
}

func propose(ctx context.Context, tx pgx.Tx, t *taskRow, res domain.WorkResult) error {
	if err := enterValidating(ctx, tx, t); err != nil {
		return err
	}
	var failed []string
	v := domain.Validation{OK: true, Checks: []domain.Check{}}
	if res.Validation == nil || !res.Validation.OK {
		failed = append(failed, i18n.T("kontrola pracovního uzlu"))
	}
	if res.Validation != nil {
		for _, c := range res.Validation.Checks[:min(len(res.Validation.Checks), 50)] {
			c = domain.Check{Name: clean(c.Name, 200), OK: c.OK, Detail: clean(c.Detail, 1000)}
			v.Checks = append(v.Checks, c)
			if !c.OK {
				failed = append(failed, c.Name)
			}
		}
	}
	if reason := checkFiles(t.Type, res.Files); reason != "" {
		failed = append(failed, reason)
	}
	if len(failed) > 0 {
		return failTask(ctx, tx, t, "validation_failed", i18n.T("Kontrola návrhu neprošla: ")+strings.Join(failed, ", "),
			i18n.T("kontrola neprošla"))
	}
	v.Checks = append(v.Checks, domain.Check{Name: i18n.T("kontrola serveru"), OK: true})

	r, err := proposeResult(ctx, tx, t, res)
	if err != nil {
		return err
	}
	r.Diff = serverDiff(res.Files)
	if err := closeProposals(ctx, tx, t.ID, "superseded"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO proposals(task_id,revision,base_revision,files,diff,fingerprint,summary,
			validation,expires_at,created_at)
		SELECT $1, coalesce(max(revision),0)+1, $2, $3, $4, $5, $6, $7,
			least(clock_timestamp()+make_interval(secs=>$8), $9), clock_timestamp()
		FROM proposals WHERE task_id=$1`,
		t.ID, domain.BaseRevision(res.Files), mustJSON(res.Files), r.Diff, domain.Fingerprint(t.ID, res.Files),
		r.Summary, mustJSON(v), domain.ProposalLifetime.Seconds(), t.Deadline); err != nil {
		return err
	}
	if err := saveResult(ctx, tx, t.ID, r); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateAwaitingApproval, i18n.T("návrh čeká na schválení"))
}

// notStarted handles an approval that lapsed before the first write: the
// proposal waits for a new decision, or expires if it is no longer live.
func notStarted(ctx context.Context, tx pgx.Tx, t *taskRow) error {
	if _, err := tx.Exec(ctx, `UPDATE approvals SET invalidated_at=clock_timestamp() WHERE invalidated_at IS NULL
		AND proposal_id IN (SELECT id FROM proposals WHERE task_id=$1)`, t.ID); err != nil {
		return err
	}
	var live bool
	if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT status='approved' AND expires_at > clock_timestamp()
		FROM proposals WHERE task_id=$1 ORDER BY revision DESC LIMIT 1), false) AND $2::timestamptz > clock_timestamp()`,
		t.ID, t.Deadline).Scan(&live); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE tasks SET apply_attempts=0 WHERE id=$1`, t.ID); err != nil {
		return err
	}
	if err := transition(ctx, tx, t, domain.StateAwaitingApproval,
		i18n.T("nasazení nezačalo, schválení už neplatí")); err != nil {
		return err
	}
	if !live {
		return expireTask(ctx, tx, t, i18n.T("platnost návrhu vypršela"))
	}
	_, err := tx.Exec(ctx, `UPDATE proposals SET status='open' WHERE task_id=$1 AND status='approved'`, t.ID)
	return err
}

// storedResult keeps what a later step needs to extend.
func storedResult(raw []byte, demo bool) (domain.TaskResult, error) {
	r := domain.TaskResult{Demo: demo}
	if raw != nil {
		if err := json.Unmarshal(raw, &r); err != nil {
			return r, err
		}
	}
	r.Demo = r.Demo || demo // a later step may be the simulated one
	if r.Timing == nil {
		r.Timing = &domain.Timing{}
	}
	return r, nil
}

// completeApply handles the applier's report. The approval stays consumed in
// every branch.
func completeApply(ctx context.Context, tx pgx.Tx, t *taskRow, res domain.WorkResult) error {
	if res.Outcome == domain.OutcomeNotStarted {
		return notStarted(ctx, tx, t)
	}
	r, err := storedResult(t.Result, t.Demo)
	if err != nil {
		return err
	}
	var approvalMS, applyMS float64
	if err := tx.QueryRow(ctx, `SELECT
		coalesce((SELECT extract(epoch FROM (a.decided_at - p.created_at))*1000 FROM approvals a
			JOIN proposals p ON p.id=a.proposal_id WHERE p.task_id=$1 AND a.consumed_at IS NOT NULL
			ORDER BY a.consumed_at DESC LIMIT 1), 0),
		coalesce((SELECT extract(epoch FROM (clock_timestamp() - max(at)))*1000 FROM task_events
			WHERE task_id=$1 AND from_state='awaiting_approval' AND to_state='applying'), 0)`,
		t.ID).Scan(&approvalMS, &applyMS); err != nil {
		return err
	}
	r.Timing.ApprovalMS, r.Timing.ApplyMS = max(int64(approvalMS), 0), max(int64(applyMS), 0)
	if res.Summary != "" {
		r.Summary = clean(res.Summary, maxSummaryBytes)
	}

	status := "superseded"
	var next func() error
	switch res.Outcome {
	case domain.OutcomeApplied:
		status = "applied"
		next = func() error {
			if err := saveResult(ctx, tx, t.ID, r); err != nil {
				return err
			}
			return transition(ctx, tx, t, domain.StateVerified, i18n.T("nasazeno a ověřeno"))
		}
	case domain.OutcomeFailed, domain.OutcomeRolledBack:
		code, why := res.ErrorCode, i18n.T("nasazení selhalo, nic se nezapsalo")
		if res.Outcome == domain.OutcomeRolledBack {
			r.RolledBack = true
			why = i18n.T("nasazení selhalo, původní stav obnoven")
		}
		if code == "" {
			code = map[domain.Outcome]string{domain.OutcomeFailed: "apply_failed", domain.OutcomeRolledBack: "rolled_back"}[res.Outcome]
		}
		next = func() error {
			if err := saveResult(ctx, tx, t.ID, r); err != nil {
				return err
			}
			return failTask(ctx, tx, t, code, res.ErrorMessage, why)
		}
	case domain.OutcomeBaseChanged:
		next = func() error {
			// A fresh proposal gets fresh attempts.
			if _, err := tx.Exec(ctx, `UPDATE tasks SET attempts=0, apply_attempts=0, result=NULL WHERE id=$1`, t.ID); err != nil {
				return err
			}
			return transition(ctx, tx, t, domain.StateQueued, i18n.T("podklad se změnil, vznikne nový návrh"))
		}
	case domain.OutcomeRollbackRequired:
		next = func() error {
			if err := saveResult(ctx, tx, t.ID, r); err != nil {
				return err
			}
			return rollbackRequired(ctx, tx, t, i18n.T("původní stav se nepodařilo ověřit"))
		}
	default:
		return domain.ErrInvalid.WithMessage(i18n.T("Neplatný výsledek pro tuto operaci."))
	}
	if err := closeProposals(ctx, tx, t.ID, status); err != nil {
		return err
	}
	return next()
}
