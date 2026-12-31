package domain

import (
	"encoding/json"
	"time"
)

// Wire types of the worker API (/v1/work/*), shared by server and workers.

type Operation string

const (
	OpPropose Operation = "propose" // read-only work producing a result or a proposal
	OpApply   Operation = "apply"   // deployment of an approved proposal
)

const (
	LeaseDuration     = 60 * time.Second
	HeartbeatInterval = 15 * time.Second
	NodeOfflineAfter  = 90 * time.Second
	ProposalLifetime  = 24 * time.Hour
	ApprovalLifetime  = 15 * time.Minute // from the click until an applier picks it up
	MaxApplyAttempts  = 3
	MaxProposalBytes  = 1 << 20
)

// Engine says where content goes. A cloud node never receives a task from a
// space without cloud consent.
type Engine string

const (
	EngineLocal Engine = "local"
	EngineCloud Engine = "cloud"
)

type Node struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Kind       string      `json:"kind"` // simulator | ha_bridge | studio | applier | work
	Engine     Engine      `json:"engine"`
	Queues     []string    `json:"queues"`
	Operations []Operation `json:"operations"`
	Projects   []string    `json:"projects,omitempty"`
	Version    string      `json:"version,omitempty"`
	LastSeenAt *time.Time  `json:"last_seen_at,omitempty"`
	Online     bool        `json:"online"`
	RevokedAt  *time.Time  `json:"revoked_at,omitempty"`
	Problem    string      `json:"problem,omitempty"` // why the node is given no work
}

// ClaimRequest: POST /v1/work/claim. 200 Assignment, or 204 when idle.
type ClaimRequest struct {
	Version string `json:"version"`
	// Engine is what the worker really does with the content. The server gives
	// nothing to a node whose registration says otherwise.
	Engine Engine `json:"engine"`
}

type Assignment struct {
	TaskID      string     `json:"task_id"`
	LeaseID     string     `json:"lease_id"`
	LeaseUntil  time.Time  `json:"lease_until"`
	Operation   Operation  `json:"operation"`
	Type        string     `json:"type"`
	Instruction string     `json:"instruction"`
	Project     string     `json:"project,omitempty"`
	Attempt     int        `json:"attempt"`
	Deadline    time.Time  `json:"deadline"`
	Demo        bool       `json:"demo"`
	Plan        *ApplyPlan `json:"plan,omitempty"` // OpApply only
}

// ApplyPlan is an approved proposal. The applier recomputes Fingerprint.
type ApplyPlan struct {
	ProposalID   string       `json:"proposal_id"`
	BaseRevision string       `json:"base_revision"`
	Fingerprint  string       `json:"fingerprint"`
	Files        []FileChange `json:"files"`
	// MayStart: the approval still holds right now (role, expiry, fingerprint).
	// Without it an applier may only finish or undo what was already begun; a
	// plan that has not touched any file ends as OutcomeNotStarted.
	MayStart bool `json:"may_start"`
	// Reconcile: a previous applier died. Inspect the real state first; never
	// blindly deploy again.
	Reconcile bool `json:"reconcile"`
}

// HeartbeatRequest: POST /v1/work/{id}/heartbeat.
type HeartbeatRequest struct {
	LeaseID string `json:"lease_id"`
	Phase   string `json:"phase,omitempty"` // "validating" moves running -> validating
}

// Phases of HeartbeatRequest a Claude Code worker reports besides "validating".
// The Hub notes each once per run; the state does not change.
const (
	PhaseCLIStarted  = "cli_started"
	PhaseCLIFinished = "cli_finished"
)

// StartRequest: POST /v1/work/{id}/start. The applier asks right before its
// first write. 204 = write now; 409 approval_invalid = write nothing.
type StartRequest struct {
	LeaseID string `json:"lease_id"`
}

type HeartbeatResponse struct {
	LeaseUntil time.Time `json:"lease_until"`
	Cancel     bool      `json:"cancel"` // the requester cancelled; stop
}

type Outcome string

const (
	OutcomeProposal         Outcome = "proposal"          // propose: Files + Validation
	OutcomeCompleted        Outcome = "completed"         // propose: finished, no deployment (see ManualDeploy)
	OutcomeFailed           Outcome = "failed"            // either; apply: nothing was written
	OutcomeRetry            Outcome = "retry"             // propose: graceful hand-back on shutdown
	OutcomeApplied          Outcome = "applied"           // apply: deployed and verified
	OutcomeBaseChanged      Outcome = "base_changed"      // apply: base differs, nothing written
	OutcomeNotStarted       Outcome = "not_started"       // apply: approval lapsed before the first write
	OutcomeRolledBack       Outcome = "rolled_back"       // apply: failed, original state verified
	OutcomeRollbackRequired Outcome = "rollback_required" // apply: state unknown or not restored
)

// WorkResult: POST /v1/work/{id}/result. Accepted only from the holder of the
// current lease; otherwise 409 lease_lost and nothing changes. A repeated
// identical delivery by the same lease is answered with 200.
type WorkResult struct {
	LeaseID    string       `json:"lease_id"`
	Outcome    Outcome      `json:"outcome"`
	Summary    string       `json:"summary,omitempty"`
	Validation *Validation  `json:"validation,omitempty"`
	Files      []FileChange `json:"files,omitempty"`
	Diff       string       `json:"diff,omitempty"` // OutcomeCompleted (code, manual HA change)
	// ManualDeploy marks a finished ha.propose_change that must not be deployed
	// automatically and says why. Only with OutcomeCompleted.
	ManualDeploy string          `json:"manual_deploy,omitempty"`
	Tests        *TestReport     `json:"tests,omitempty"`
	Output       json.RawMessage `json:"output,omitempty"`
	ErrorCode    string          `json:"error_code,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
	// Demo marks a simulated source or worker. It can only add the mark: the Hub
	// keeps a task demo when either the task or any of its results says so.
	Demo bool `json:"demo,omitempty"`
}
