package tasks

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"

	"familyhub/internal/audit"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

func (s *Service) mac(proposalID string) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte("approve:" + proposalID))
	return m.Sum(nil)
}

func (s *Service) approvalToken(proposalID string) string {
	return proposalID + "." + base64.RawURLEncoding.EncodeToString(s.mac(proposalID))
}

// adminOf returns nil for a logged-in home administrator of the task's space.
// Others learn about the task's existence only if they can already see it.
func adminOf(id *domain.Identity, spaceID, requesterID string) error {
	access, ok := id.RoleIn(spaceID)
	if ok && access.Role == domain.RoleHomeAdmin && id.ConnectionKind == domain.ConnSession &&
		id.Principal.Profile == domain.ProfileAdult {
		return nil
	}
	if id.Principal.Profile == domain.ProfileAdult && visible(id, spaceID, requesterID) {
		return domain.ErrForbidden
	}
	return domain.ErrNotFound
}

func (s *Service) ProposalByApprovalToken(ctx context.Context, id *domain.Identity, token string) (domain.Task, domain.Proposal, error) {
	var t domain.Task
	var p domain.Proposal
	if id == nil || id.ConnectionKind != domain.ConnSession {
		return t, p, domain.ErrForbidden
	}
	proposalID, sig, _ := strings.Cut(token, ".")
	mac, err := base64.RawURLEncoding.Strict().DecodeString(sig)
	if len(s.secret) == 0 || err != nil || !uuidRe.MatchString(proposalID) || !hmac.Equal(mac, s.mac(proposalID)) {
		return t, p, domain.ErrNotFound
	}
	var taskID, spaceID, requesterID string
	err = s.pool.QueryRow(ctx, `SELECT t.id, t.space_id, t.requester_id FROM proposals p JOIN tasks t ON t.id=p.task_id
		WHERE p.id=$1`, proposalID).Scan(&taskID, &spaceID, &requesterID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, p, domain.ErrNotFound
	}
	if err != nil {
		return t, p, err
	}
	if err := adminOf(id, spaceID, requesterID); err != nil {
		return t, p, err
	}
	if t, err = s.load(ctx, id, taskID); err != nil {
		return t, p, err
	}
	p, err = loadProposal(ctx, s.pool, "id=$2", true, proposalID)
	return t, p, err
}

func (s *Service) Decide(ctx context.Context, id *domain.Identity, proposalID, fingerprint string, approve bool) (domain.Task, error) {
	var none domain.Task
	op, decision := "task.approve", "approve"
	if !approve {
		op, decision = "task.reject", "reject"
	}
	// Only a person in a browser decides; agent and node credentials never do.
	if id == nil || id.ConnectionKind != domain.ConnSession {
		if id != nil {
			audit.Denied(ctx, s.pool, id, op, "proposal", "", domain.ErrForbidden)
		}
		return none, domain.ErrForbidden
	}
	if !uuidRe.MatchString(proposalID) {
		return none, domain.ErrNotFound
	}
	var taskID string
	err := s.tx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT task_id FROM proposals WHERE id=$1`, proposalID).Scan(&taskID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrNotFound
		}
		if err != nil {
			return err
		}
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := adminOf(id, t.SpaceID, t.RequesterID); err != nil {
			return err
		}
		var status, want string
		var live, approvalLive bool
		if err := tx.QueryRow(ctx, `SELECT status, fingerprint, expires_at > clock_timestamp(),
			EXISTS(SELECT 1 FROM approvals a WHERE a.proposal_id=p.id AND a.decision='approve'
				AND a.invalidated_at IS NULL AND (a.consumed_at IS NOT NULL OR a.expires_at > clock_timestamp()))
			FROM proposals p WHERE id=$1`, proposalID).Scan(&status, &want, &live, &approvalLive); err != nil {
			return err
		}
		if fingerprint != want {
			return domain.ErrStateConflict.WithMessage(i18n.T("Návrh se liší od toho, který jste viděli. Načtěte ho znovu."))
		}
		// A repeated click reports the outcome of the first one.
		if (approve && approvalLive && (status == "approved" || status == "applied")) || (!approve && status == "rejected") {
			return nil
		}
		// An approval that ran out before anyone picked it up may be given again.
		lapsed := status == "approved" && !approvalLive
		if t.State != domain.StateAwaitingApproval || (status != "open" && !lapsed) {
			return domain.ErrStateConflict.WithMessage(i18n.T("O tomto návrhu už nelze rozhodnout."))
		}
		var inTime bool
		if err := tx.QueryRow(ctx, `SELECT $1::timestamptz > clock_timestamp()`, t.Deadline).Scan(&inTime); err != nil {
			return err
		}
		if !live || !inTime {
			return domain.ErrStateConflict.WithMessage(i18n.T("Platnost návrhu vypršela."))
		}
		if _, err := tx.Exec(ctx, `UPDATE approvals SET invalidated_at=clock_timestamp()
			WHERE proposal_id=$1 AND consumed_at IS NULL AND invalidated_at IS NULL`, proposalID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO approvals(proposal_id,fingerprint,decision,decided_by,decided_at,expires_at)
			VALUES($1,$2,$3,$4,clock_timestamp(),clock_timestamp()+make_interval(secs=>$5))`,
			proposalID, want, decision, id.Principal.ID, domain.ApprovalLifetime.Seconds()); err != nil {
			return err
		}
		newStatus := "approved"
		if !approve {
			newStatus = "rejected"
		}
		if _, err := tx.Exec(ctx, `UPDATE proposals SET status=$2 WHERE id=$1`, proposalID, newStatus); err != nil {
			return err
		}
		if approve {
			err = note(ctx, tx, t, noteApproved)
		} else {
			err = transition(ctx, tx, t, domain.StateRejected, i18n.T("návrh zamítnut"))
		}
		if err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, op, "proposal", proposalID, "ok")
	})
	if err != nil {
		if errors.Is(err, domain.ErrForbidden) || errors.Is(err, domain.ErrStateConflict) {
			audit.Denied(ctx, s.pool, id, op, "proposal", proposalID, err)
		}
		return none, err
	}
	return s.withProposal(ctx, id, taskID)
}

func (s *Service) ResolveRollback(ctx context.Context, id *domain.Identity, taskID, text string) (domain.Task, error) {
	var none domain.Task
	if id == nil || id.ConnectionKind != domain.ConnSession {
		return none, domain.ErrForbidden
	}
	err := s.tx(ctx, func(tx pgx.Tx) error {
		t, err := lockTask(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if err := adminOf(id, t.SpaceID, t.RequesterID); err != nil {
			return err
		}
		if t.State != domain.StateRollbackRequired {
			return domain.ErrStateConflict
		}
		msg := i18n.T("ruční obnova potvrzena")
		if text = strings.TrimSpace(clean(text, 500)); text != "" {
			msg += ": " + text
		}
		if err := transition(ctx, tx, t, domain.StateFailed, msg); err != nil {
			return err
		}
		return audit.Write(ctx, tx, id, "task.resolve_rollback", "task", t.ID, "ok")
	})
	if err != nil {
		return none, err
	}
	return s.withProposal(ctx, id, taskID)
}
