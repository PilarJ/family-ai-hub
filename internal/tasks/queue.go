package tasks

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

// lockNode re-reads the node inside the transaction. The shared lock makes
// revocation and work of the same node happen strictly one after the other.
func lockNode(ctx context.Context, tx pgx.Tx, n *domain.Node) (domain.Node, error) {
	var cur domain.Node
	var ops []string
	if n == nil {
		return cur, domain.ErrUnauthorized
	}
	err := tx.QueryRow(ctx, `SELECT id, engine, queues, operations, projects FROM nodes
		WHERE id=$1 AND revoked_at IS NULL FOR SHARE`, n.ID).Scan(&cur.ID, &cur.Engine, &cur.Queues, &ops, &cur.Projects)
	if errors.Is(err, pgx.ErrNoRows) {
		return cur, domain.ErrUnauthorized
	}
	for _, o := range ops {
		cur.Operations = append(cur.Operations, domain.Operation(o))
	}
	return cur, err
}

// $1 queues, $2 projects, $3 engine is local, $4 may propose, $5 may apply,
// $6 the task types of this realm.
const candidateSQL = `SELECT t.id FROM tasks t JOIN spaces s ON s.id=t.space_id
	WHERE t.state IN ('queued','running','validating','awaiting_approval','applying')
	AND t.type = ANY($6) AND t.queue = ANY($1) AND (t.project='' OR t.project = ANY($2)) AND ($3 OR s.cloud_consent)
	AND (
		($4 AND t.deadline > clock_timestamp() AND (t.state='queued'
			OR (t.state IN ('running','validating') AND t.lease_until < clock_timestamp())))
		OR ($5 AND t.state='applying' AND t.lease_until < clock_timestamp())
		OR ($5 AND t.state='awaiting_approval' AND EXISTS (
			SELECT 1 FROM proposals p JOIN approvals a ON a.proposal_id=p.id
			WHERE p.task_id=t.id AND p.status='approved' AND a.decision='approve'
			AND a.consumed_at IS NULL AND a.invalidated_at IS NULL))
	)
	ORDER BY t.created_at, t.id LIMIT 1 FOR UPDATE OF t SKIP LOCKED`

func (s *Service) Claim(ctx context.Context, n *domain.Node, req domain.ClaimRequest) (*domain.Assignment, error) {
	if n == nil {
		return nil, domain.ErrUnauthorized
	}
	if err := s.checkEngine(ctx, n.ID, req.Engine); err != nil {
		return nil, err
	}
	if v := clean(req.Version, 100); v != "" && v != n.Version {
		if _, err := s.pool.Exec(ctx, `UPDATE nodes SET version=$2 WHERE id=$1 AND revoked_at IS NULL`, n.ID, v); err != nil {
			return nil, err
		}
	}
	var out *domain.Assignment
	err := s.tx(ctx, func(tx pgx.Tx) error {
		node, err := lockNode(ctx, tx, n)
		if err != nil {
			return err
		}
		projects := node.Projects
		if projects == nil {
			projects = []string{}
		}
		// A candidate that turns out to be unclaimable changes state and the
		// next one is tried; the bound only keeps the transaction short.
		for range 20 {
			var taskID string
			err := tx.QueryRow(ctx, candidateSQL, node.Queues, projects, node.Engine == domain.EngineLocal,
				slices.Contains(node.Operations, domain.OpPropose),
				slices.Contains(node.Operations, domain.OpApply),
				slices.Collect(maps.Keys(s.types()))).Scan(&taskID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			t, err := lockTask(ctx, tx, taskID)
			if err != nil {
				return err
			}
			// A started deployment is exempt: its real state must be established.
			if t.State != domain.StateApplying {
				allowed, err := requesterMayWrite(ctx, tx, t)
				if err != nil {
					return err
				}
				if !allowed {
					if err := cancelOrphaned(ctx, tx, t, node.ID); err != nil {
						return err
					}
					continue
				}
			}
			switch t.State {
			case domain.StateAwaitingApproval:
				out, err = s.claimApproved(ctx, tx, t, node.ID)
			case domain.StateApplying:
				out, err = s.claimReconcile(ctx, tx, t, node.ID)
			default:
				out, err = s.claimPropose(ctx, tx, t, node.ID)
			}
			if err != nil {
				return err
			}
			if out != nil {
				return audit.WriteNode(ctx, tx, node.ID, "task.claim", "task", t.ID, "ok")
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// requesterMayReadWork is the company counterpart of requesterMayWrite: the
// requester must still have the right to the invoice overview.
func requesterMayReadWork(ctx context.Context, tx pgx.Tx, t *taskRow) (bool, error) {
	var p domain.Principal
	var role domain.Role
	err := tx.QueryRow(ctx, `SELECT p.profile, p.allowed_tools, m.role FROM principals p
		JOIN memberships m ON m.principal_id=p.id
		WHERE p.id=$1 AND p.status='active' AND p.revoked_at IS NULL
		AND m.space_id=$2 AND m.revoked_at IS NULL FOR SHARE`, t.RequesterID, t.SpaceID).
		Scan(&p.Profile, &p.AllowedTools, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	id := domain.Identity{Principal: p, Access: []domain.Access{{Space: domain.Space{Kind: domain.SpaceWork}, Role: role}}}
	return role == domain.RoleWorkReader && id.CanReadWork(), nil
}

// requesterMayWrite reports whether the requester is still active, has write
// access to the task's space and, for project work, still holds the grant. The
// shared locks serialise it with a revocation.
func requesterMayWrite(ctx context.Context, tx pgx.Tx, t *taskRow) (bool, error) {
	if t.Type == domain.TaskWorkInvoices {
		return requesterMayReadWork(ctx, tx, t)
	}
	var role domain.Role
	err := tx.QueryRow(ctx, `SELECT m.role FROM principals p JOIN memberships m ON m.principal_id=p.id
		WHERE p.id=$1 AND p.status='active' AND p.revoked_at IS NULL
		AND m.space_id=$2 AND m.revoked_at IS NULL FOR SHARE`, t.RequesterID, t.SpaceID).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if mayWrite := (domain.Access{Role: role}).CanWrite(); !mayWrite || t.Project == "" {
		return mayWrite, nil
	}
	var one int
	err = tx.QueryRow(ctx, `SELECT 1 FROM project_grants WHERE principal_id=$1 AND project=$2
		AND revoked_at IS NULL FOR SHARE`, t.RequesterID, t.Project).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func cancelOrphaned(ctx context.Context, tx pgx.Tx, t *taskRow, nodeID string) error {
	if err := closeProposals(ctx, tx, t.ID, "superseded"); err != nil {
		return err
	}
	if err := transition(ctx, tx, t, domain.StateCancelled, i18n.T("zadavatel ztratil oprávnění")); err != nil {
		return err
	}
	return audit.WriteNode(ctx, tx, nodeID, "task.cancel", "task", t.ID, "ok")
}

// lease hands the task to a node and returns the assignment skeleton.
func lease(ctx context.Context, tx pgx.Tx, t *taskRow, nodeID string, op domain.Operation) (*domain.Assignment, error) {
	now, err := dbNow(ctx, tx)
	if err != nil {
		return nil, err
	}
	a := &domain.Assignment{TaskID: t.ID, LeaseUntil: now.Add(domain.LeaseDuration), Operation: op, Type: t.Type,
		Instruction: t.Instruction, Project: t.Project, Deadline: t.Deadline, Demo: t.Demo}
	attempts := "attempts"
	if op == domain.OpApply {
		attempts = "apply_attempts"
	}
	err = tx.QueryRow(ctx, `UPDATE tasks SET lease_id=gen_random_uuid(), lease_node_id=$2, lease_until=$3,
		`+attempts+`=`+attempts+`+1, started_at=coalesce(started_at,$4) WHERE id=$1 RETURNING lease_id, `+attempts,
		t.ID, nodeID, a.LeaseUntil, now).Scan(&a.LeaseID, &a.Attempt)
	return a, err
}

func (s *Service) claimPropose(ctx context.Context, tx pgx.Tx, t *taskRow, nodeID string) (*domain.Assignment, error) {
	if t.State != domain.StateQueued {
		if err := releaseLease(ctx, tx, t, i18n.T("pronájem vypršel")); err != nil {
			return nil, err
		}
		if t.State != domain.StateQueued {
			return nil, nil
		}
	}
	a, err := lease(ctx, tx, t, nodeID, domain.OpPropose)
	if err != nil {
		return nil, err
	}
	return a, transition(ctx, tx, t, domain.StateRunning, i18n.T("převzato pracovním uzlem"))
}

// plan loads the latest proposal and verifies that its content still matches
// its fingerprint.
func plan(ctx context.Context, tx pgx.Tx, taskID string) (domain.Proposal, *domain.ApplyPlan, error) {
	p, err := loadProposal(ctx, tx, "task_id=$2 ORDER BY revision DESC LIMIT 1", true, taskID)
	if err != nil {
		return p, nil, err
	}
	if domain.Fingerprint(taskID, p.Files) != p.Fingerprint {
		return p, nil, nil
	}
	return p, &domain.ApplyPlan{ProposalID: p.ID, BaseRevision: p.BaseRevision, Fingerprint: p.Fingerprint, Files: p.Files}, nil
}

// approverHolds reports whether the approver may still approve. The shared
// locks serialise it with a concurrent revocation.
func approverHolds(ctx context.Context, tx pgx.Tx, approver, spaceID string) (bool, error) {
	var one int
	err := tx.QueryRow(ctx, `SELECT 1 FROM principals p JOIN memberships m ON m.principal_id=p.id
		WHERE p.id=$1 AND p.status='active' AND p.revoked_at IS NULL AND p.profile='adult'
		AND m.space_id=$2 AND m.role=$3 AND m.revoked_at IS NULL FOR SHARE`,
		approver, spaceID, domain.RoleHomeAdmin).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// stillApproved reports whether the consumed approval of a started deployment
// would still allow a first write now.
func stillApproved(ctx context.Context, tx pgx.Tx, t *taskRow, p domain.Proposal) (bool, error) {
	var approver string
	var holds bool
	err := tx.QueryRow(ctx, `SELECT a.decided_by, a.invalidated_at IS NULL AND a.expires_at > clock_timestamp()
			AND a.fingerprint=p.fingerprint AND p.status='approved' AND p.expires_at > clock_timestamp()
		FROM approvals a JOIN proposals p ON p.id=a.proposal_id
		WHERE p.id=$1 AND a.decision='approve' AND a.consumed_at IS NOT NULL
		ORDER BY a.consumed_at DESC LIMIT 1 FOR UPDATE OF a`, p.ID).Scan(&approver, &holds)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil || !holds {
		return false, err
	}
	return approverHolds(ctx, tx, approver, t.SpaceID)
}

// claimApproved revalidates the approval in the claiming transaction and
// consumes it.
func (s *Service) claimApproved(ctx context.Context, tx pgx.Tx, t *taskRow, nodeID string) (*domain.Assignment, error) {
	p, ap, err := plan(ctx, tx, t.ID)
	if err != nil {
		return nil, err
	}
	var approvalID, fingerprint, approver string
	var approvalLive bool
	err = tx.QueryRow(ctx, `SELECT id, fingerprint, decided_by, expires_at > clock_timestamp() FROM approvals
		WHERE proposal_id=$1 AND decision='approve' AND consumed_at IS NULL AND invalidated_at IS NULL
		ORDER BY decided_at DESC LIMIT 1 FOR UPDATE`, p.ID).Scan(&approvalID, &fingerprint, &approver, &approvalLive)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, note(ctx, tx, t, i18n.T("schválení neplatí"))
	}
	if err != nil {
		return nil, err
	}
	now, err := dbNow(ctx, tx)
	if err != nil {
		return nil, err
	}
	if !p.ExpiresAt.After(now) || !t.Deadline.After(now) {
		return nil, expireTask(ctx, tx, t, i18n.T("platnost návrhu vypršela"))
	}
	why := ""
	switch {
	case ap == nil || p.Status != "approved" || fingerprint != p.Fingerprint:
		why = i18n.T("schválení neodpovídá návrhu")
	case !approvalLive:
		why = i18n.T("schválení vypršelo")
	default:
		holds, err := approverHolds(ctx, tx, approver, t.SpaceID)
		if err != nil {
			return nil, err
		}
		if !holds {
			why = i18n.T("schvalující už nemá oprávnění")
		}
	}
	if why != "" {
		return nil, revokeApproval(ctx, tx, t, approvalID, p.ID, why)
	}
	if _, err := tx.Exec(ctx, `UPDATE approvals SET consumed_at=clock_timestamp() WHERE id=$1`, approvalID); err != nil {
		return nil, err
	}
	a, err := lease(ctx, tx, t, nodeID, domain.OpApply)
	if err != nil {
		return nil, err
	}
	ap.MayStart = true
	a.Plan = ap
	return a, transition(ctx, tx, t, domain.StateApplying, i18n.T("nasazování zahájeno"))
}

// revokeApproval invalidates an unused approval; the proposal waits for a new one.
func revokeApproval(ctx context.Context, tx pgx.Tx, t *taskRow, approvalID, proposalID, why string) error {
	if _, err := tx.Exec(ctx, `UPDATE approvals SET invalidated_at=clock_timestamp() WHERE id=$1`, approvalID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE proposals SET status='open' WHERE id=$1 AND status='approved'
		AND expires_at > clock_timestamp()`, proposalID); err != nil {
		return err
	}
	return note(ctx, tx, t, why+i18n.T(", je potřeba nové rozhodnutí"))
}

func rollbackRequired(ctx context.Context, tx pgx.Tx, t *taskRow, why string) error {
	if _, err := tx.Exec(ctx, `UPDATE tasks SET lease_id=NULL, lease_until=NULL WHERE id=$1`, t.ID); err != nil {
		return err
	}
	if err := setError(ctx, tx, t.ID, "rollback_required", i18n.T("Stav cíle nelze ověřit, je nutný ruční zásah.")); err != nil {
		return err
	}
	return transition(ctx, tx, t, domain.StateRollbackRequired, why)
}

func (s *Service) claimReconcile(ctx context.Context, tx pgx.Tx, t *taskRow, nodeID string) (*domain.Assignment, error) {
	if t.ApplyAttempts >= domain.MaxApplyAttempts {
		return nil, rollbackRequired(ctx, tx, t, i18n.T("opakované selhání nasazení"))
	}
	p, ap, err := plan(ctx, tx, t.ID)
	if err != nil {
		return nil, err
	}
	if ap == nil {
		return nil, rollbackRequired(ctx, tx, t, i18n.T("obsah návrhu neodpovídá otisku"))
	}
	// The lease is handed out either way: a begun write must be finished or
	// undone. Only a first write needs the approval to hold now.
	ap.Reconcile = true
	if ap.MayStart, err = stillApproved(ctx, tx, t, p); err != nil {
		return nil, err
	}
	a, err := lease(ctx, tx, t, nodeID, domain.OpApply)
	if err != nil {
		return nil, err
	}
	a.Plan = ap
	return a, note(ctx, tx, t, i18n.T("nasazení převzal další uzel, ověřuje skutečný stav"))
}

// Start is asked by an applier right before its first write. The claim decided
// MayStart before the backup was made; the decision must still hold now.
func (s *Service) Start(ctx context.Context, n *domain.Node, taskID string, req domain.StartRequest) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		node, t, now, err := leased(ctx, tx, n, taskID, req.LeaseID)
		if err != nil {
			return err
		}
		if t.State != domain.StateApplying || t.LeaseUntil == nil || !t.LeaseUntil.After(now) {
			return domain.ErrLeaseLost
		}
		p, ap, err := plan(ctx, tx, t.ID)
		if err != nil {
			return err
		}
		holds, err := requesterMayWrite(ctx, tx, t)
		if err != nil {
			return err
		}
		if holds && ap != nil {
			if holds, err = stillApproved(ctx, tx, t, p); err != nil {
				return err
			}
		}
		if !holds || ap == nil {
			return domain.ErrApprovalInvalid
		}
		if err := note(ctx, tx, t, noteWriteAllowed); err != nil {
			return err
		}
		return audit.WriteNode(ctx, tx, node.ID, "task.start", "task", t.ID, "ok")
	})
}

// leased locks the node and the task and checks that the node holds its lease.
func leased(ctx context.Context, tx pgx.Tx, n *domain.Node, taskID, leaseID string) (domain.Node, *taskRow, time.Time, error) {
	var now time.Time
	node, err := lockNode(ctx, tx, n)
	if err != nil {
		return node, nil, now, err
	}
	t, err := lockTask(ctx, tx, taskID)
	if errors.Is(err, domain.ErrNotFound) {
		return node, nil, now, domain.ErrLeaseLost
	}
	if err != nil {
		return node, nil, now, err
	}
	if t.LeaseID == "" || t.LeaseID != leaseID || t.LeaseNode != node.ID {
		return node, nil, now, domain.ErrLeaseLost
	}
	now, err = dbNow(ctx, tx)
	return node, t, now, err
}

// notePhase records the start and end of Claude Code once per run, so that its
// duration can be told apart from preparing the copy.
func notePhase(ctx context.Context, tx pgx.Tx, t *taskRow, phase string) error {
	var text string
	switch phase {
	case domain.PhaseCLIStarted:
		text = noteCLIStarted
	case domain.PhaseCLIFinished:
		text = noteCLIFinished
	default:
		return nil
	}
	var noted bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM task_events WHERE task_id=$1 AND note=$2
		AND id > coalesce((SELECT max(id) FROM task_events WHERE task_id=$1
			AND from_state='queued' AND to_state='running'), 0))`, t.ID, text).Scan(&noted); err != nil || noted {
		return err
	}
	return note(ctx, tx, t, text)
}

func (s *Service) Heartbeat(ctx context.Context, n *domain.Node, taskID string, req domain.HeartbeatRequest) (domain.HeartbeatResponse, error) {
	var resp domain.HeartbeatResponse
	err := s.tx(ctx, func(tx pgx.Tx) error {
		_, t, now, err := leased(ctx, tx, n, taskID, req.LeaseID)
		if err != nil {
			return err
		}
		switch t.State {
		case domain.StateCancelled, domain.StateExpired:
			resp = domain.HeartbeatResponse{LeaseUntil: now, Cancel: true}
			return nil
		case domain.StateRunning, domain.StateValidating, domain.StateApplying:
		default:
			return domain.ErrLeaseLost
		}
		if t.LeaseUntil == nil || !t.LeaseUntil.After(now) {
			return domain.ErrLeaseLost
		}
		if t.State != domain.StateApplying && !t.Deadline.After(now) {
			resp = domain.HeartbeatResponse{LeaseUntil: now, Cancel: true}
			return expireTask(ctx, tx, t, i18n.T("vypršel termín"))
		}
		resp.LeaseUntil = now.Add(domain.LeaseDuration)
		if _, err := tx.Exec(ctx, `UPDATE tasks SET lease_until=$2, updated_at=$3 WHERE id=$1`,
			t.ID, resp.LeaseUntil, now); err != nil {
			return err
		}
		if t.State != domain.StateApplying {
			if err := notePhase(ctx, tx, t, req.Phase); err != nil {
				return err
			}
		}
		if req.Phase == "validating" && t.State == domain.StateRunning {
			return transition(ctx, tx, t, domain.StateValidating, i18n.T("probíhá kontrola"))
		}
		return nil
	})
	if err != nil {
		return domain.HeartbeatResponse{}, err
	}
	return resp, nil
}
