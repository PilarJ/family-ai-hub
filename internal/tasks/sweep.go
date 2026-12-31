package tasks

import (
	"context"
	"strconv"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

const sweepBatch = 100

// Sweep expires whatever nobody is going to touch. Parallel runs skip each
// other's rows.
func (s *Service) Sweep(ctx context.Context) error {
	steps := []struct {
		where  string // over tasks t
		handle func(context.Context, pgx.Tx, *taskRow) error
	}{
		{`t.finished_at IS NULL AND t.deadline < clock_timestamp()
			AND t.state IN ('queued','running','validating','awaiting_approval')`,
			func(ctx context.Context, tx pgx.Tx, t *taskRow) error {
				return expireTask(ctx, tx, t, i18n.T("vypršel termín"))
			}},
		{`t.state='awaiting_approval' AND EXISTS(SELECT 1 FROM proposals p WHERE p.task_id=t.id
			AND p.status IN ('open','approved') AND p.expires_at < clock_timestamp())`,
			func(ctx context.Context, tx pgx.Tx, t *taskRow) error {
				return expireTask(ctx, tx, t, i18n.T("platnost návrhu vypršela"))
			}},
		{`t.state='awaiting_approval' AND EXISTS(SELECT 1 FROM proposals p JOIN approvals a ON a.proposal_id=p.id
			WHERE p.task_id=t.id AND a.decision='approve' AND a.consumed_at IS NULL AND a.invalidated_at IS NULL
			AND a.expires_at < clock_timestamp())`,
			expireApproval},
		{`t.state IN ('running','validating') AND t.lease_until < clock_timestamp()`,
			func(ctx context.Context, tx pgx.Tx, t *taskRow) error {
				return releaseLease(ctx, tx, t, i18n.T("pronájem vypršel"))
			}},
		{`t.state='applying' AND t.lease_until < clock_timestamp() AND t.apply_attempts >= ` + strconv.Itoa(domain.MaxApplyAttempts),
			func(ctx context.Context, tx pgx.Tx, t *taskRow) error {
				return rollbackRequired(ctx, tx, t, i18n.T("opakované selhání nasazení"))
			}},
	}
	for _, step := range steps {
		err := s.tx(ctx, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `SELECT t.id FROM tasks t WHERE `+step.where+
				` ORDER BY t.created_at LIMIT $1 FOR UPDATE SKIP LOCKED`, sweepBatch)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			for _, id := range ids {
				t, err := lockTask(ctx, tx, id)
				if err != nil {
					return err
				}
				if err := step.handle(ctx, tx, t); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func expireApproval(ctx context.Context, tx pgx.Tx, t *taskRow) error {
	var approvalID, proposalID string
	err := tx.QueryRow(ctx, `SELECT a.id, p.id FROM proposals p JOIN approvals a ON a.proposal_id=p.id
		WHERE p.task_id=$1 AND a.decision='approve' AND a.consumed_at IS NULL AND a.invalidated_at IS NULL
		AND a.expires_at < clock_timestamp() LIMIT 1`, t.ID).Scan(&approvalID, &proposalID)
	if err != nil {
		return err
	}
	if t.State != domain.StateAwaitingApproval {
		return nil
	}
	return revokeApproval(ctx, tx, t, approvalID, proposalID, i18n.T("schválení vypršelo"))
}
