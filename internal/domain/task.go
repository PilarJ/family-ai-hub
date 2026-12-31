package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"time"
)

type TaskState string

const (
	StateQueued           TaskState = "queued"
	StateRunning          TaskState = "running"
	StateValidating       TaskState = "validating"
	StateAwaitingApproval TaskState = "awaiting_approval"
	StateApplying         TaskState = "applying"
	StateVerified         TaskState = "verified"
	// StateManualDeploy: the change is prepared but NOT deployed; a person has
	// to apply it by hand. Terminal, never approvable.
	StateManualDeploy     TaskState = "manual_deploy_required"
	StateRejected         TaskState = "rejected"
	StateFailed           TaskState = "failed"
	StateCancelled        TaskState = "cancelled"
	StateExpired          TaskState = "expired"
	StateRollbackRequired TaskState = "rollback_required"
)

// transitions is the complete state machine.
//   - running/validating -> queued: lease expired, attempts left
//   - applying -> queued: base changed before anything was written, a new proposal is needed
//   - applying -> awaiting_approval: nothing was written and the approval lapsed;
//     a new decision is needed, the consumed approval is never reused
//   - validating -> verified: types without deployment
var transitions = map[TaskState][]TaskState{
	StateQueued:           {StateRunning, StateCancelled, StateExpired},
	StateRunning:          {StateValidating, StateQueued, StateFailed, StateCancelled, StateExpired},
	StateValidating:       {StateAwaitingApproval, StateVerified, StateManualDeploy, StateQueued, StateFailed, StateCancelled, StateExpired},
	StateAwaitingApproval: {StateApplying, StateRejected, StateCancelled, StateExpired},
	StateApplying:         {StateVerified, StateFailed, StateRollbackRequired, StateQueued, StateAwaitingApproval},
	StateRollbackRequired: {StateFailed}, // the owner confirms manual recovery
}

func CanTransition(from, to TaskState) bool { return slices.Contains(transitions[from], to) }
func (s TaskState) Terminal() bool          { return len(transitions[s]) == 0 }

const (
	TaskHAPropose     = "ha.propose_change"
	TaskCodePropose   = "code.propose_change"
	TaskTextSummarize = "text.summarize"
)

// TaskType is the server-side registry entry. The caller never picks the target.
type TaskType struct {
	Name          string
	Queue         string
	Spaces        []SpaceKind // where it may be created; write access is always needed
	NeedsApproval bool        // produces a Proposal that a human approves and an applier deploys
	NeedsProject  bool
	MaxAttempts   int
	Timeout       time.Duration
}

var TaskTypes = map[string]TaskType{
	TaskHAPropose:     {TaskHAPropose, "home", []SpaceKind{SpaceHome}, true, false, 3, 24 * time.Hour},
	TaskCodePropose:   {TaskCodePropose, "code", []SpaceKind{SpacePrivate}, false, true, 2, 24 * time.Hour},
	TaskTextSummarize: {TaskTextSummarize, "text", []SpaceKind{SpacePrivate, SpaceParents, SpaceFamily, SpaceHome}, false, false, 3, 24 * time.Hour},
}

// The company realm knows exactly one kind of task: the read-only invoice
// overview of a day. It is kept apart from TaskTypes so that the family
// interfaces neither offer nor accept it.
const (
	TaskWorkInvoices = "work.invoice_summary"
	QueueWork        = "work"
)

var WorkTaskTypes = map[string]TaskType{
	TaskWorkInvoices: {TaskWorkInvoices, QueueWork, []SpaceKind{SpaceWork}, false, false, 3, 24 * time.Hour},
}

// TaskTypeOf looks a stored task's type up in either realm.
func TaskTypeOf(name string) TaskType {
	if t, ok := WorkTaskTypes[name]; ok {
		return t
	}
	return TaskTypes[name]
}

type Task struct {
	ID             string      `json:"id"`
	SpaceID        string      `json:"space_id"`
	Space          string      `json:"space"`
	RequesterID    string      `json:"requester_id"`
	RequesterName  string      `json:"requester"`
	Type           string      `json:"type"`
	Target         string      `json:"target"`
	Instruction    string      `json:"instruction"`
	Project        string      `json:"project,omitempty"`
	State          TaskState   `json:"state"`
	StateNote      string      `json:"state_note,omitempty"` // Czech, e.g. waiting for an offline node
	Demo           bool        `json:"demo"`
	IdempotencyKey string      `json:"idempotency_key"`
	Attempts       int         `json:"attempts"`
	Deadline       time.Time   `json:"deadline"`
	LeaseUntil     *time.Time  `json:"lease_until,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
	StartedAt      *time.Time  `json:"started_at,omitempty"`
	UpdatedAt      time.Time   `json:"updated_at"`
	FinishedAt     *time.Time  `json:"finished_at,omitempty"`
	Result         *TaskResult `json:"result,omitempty"`
	Proposal       *Proposal   `json:"proposal,omitempty"` // latest one, Get only
	ErrorCode      string      `json:"error_code,omitempty"`
	ErrorMessage   string      `json:"error_message,omitempty"`
	// ApprovalPath is set for callers allowed to approve while awaiting approval.
	// Opening it never approves anything.
	ApprovalPath string `json:"approval_path,omitempty"`
}

type TaskResult struct {
	Summary string          `json:"summary"`
	Diff    string          `json:"diff,omitempty"`
	Tests   *TestReport     `json:"tests,omitempty"`
	Output  json.RawMessage `json:"output,omitempty"`
	// ManualDeploy says why the Diff has to be applied by hand (not deployed).
	ManualDeploy string  `json:"manual_deploy,omitempty"`
	RolledBack   bool    `json:"rolled_back,omitempty"`
	Demo         bool    `json:"demo"`
	Timing       *Timing `json:"timing,omitempty"`
}

// Timing separates the phases required by A12.
type Timing struct {
	QueuedMS   int64 `json:"queued_ms"`
	RunMS      int64 `json:"run_ms"`
	ApprovalMS int64 `json:"approval_ms,omitempty"`
	ApplyMS    int64 `json:"apply_ms,omitempty"`
}

type TestReport struct {
	Command  string `json:"command"`
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
}

type TaskInput struct {
	Type           string     `json:"type"`
	Space          string     `json:"space"`
	Instruction    string     `json:"instruction"`
	Project        string     `json:"project,omitempty"`
	IdempotencyKey string     `json:"idempotency_key"`
	Deadline       *time.Time `json:"deadline,omitempty"`
}

type TaskQuery struct {
	Text   string // matches the instruction, same normalisation as memory search
	Space  string
	State  string
	Limit  int
	Cursor string
}

type TaskPage struct {
	Items      []Task `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

type TaskEvent struct {
	At   time.Time `json:"at"`
	From TaskState `json:"from,omitempty"`
	To   TaskState `json:"to"`
	Note string    `json:"note,omitempty"`
}

type Proposal struct {
	ID           string       `json:"id"`
	TaskID       string       `json:"task_id"`
	Revision     int          `json:"revision"`
	BaseRevision string       `json:"base_revision"`
	Diff         string       `json:"diff"` // computed by the server from Files
	Files        []FileChange `json:"files,omitempty"`
	Fingerprint  string       `json:"fingerprint"`
	Summary      string       `json:"summary"`
	Validation   Validation   `json:"validation"`
	Status       string       `json:"status"` // open | approved | rejected | superseded | applied | expired
	ExpiresAt    time.Time    `json:"expires_at"`
	CreatedAt    time.Time    `json:"created_at"`
}

type Validation struct {
	OK     bool    `json:"ok"`
	Checks []Check `json:"checks"`
}

type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// FileChange carries full contents. nil means the file does not exist.
type FileChange struct {
	Path   string  `json:"path"` // relative, slash separated, no ".."
	Before *string `json:"before"`
	After  *string `json:"after"`
}

func contentHash(s *string) string {
	if s == nil {
		return "absent"
	}
	h := sha256.Sum256([]byte(*s))
	return hex.EncodeToString(h[:])
}

// BaseRevision identifies the exact state the proposal was made against.
func BaseRevision(files []FileChange) string { return digest("base", files, true, false) }

// AppliedRevision identifies the expected state after deployment.
func AppliedRevision(files []FileChange) string { return digest("after", files, false, true) }

// Fingerprint binds an approval to one task and the exact before and after contents.
func Fingerprint(taskID string, files []FileChange) string {
	return digest("proposal:"+taskID, files, true, true)
}

func digest(label string, files []FileChange, before, after bool) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b FileChange) int {
		if a.Path < b.Path {
			return -1
		}
		if a.Path > b.Path {
			return 1
		}
		return 0
	})
	rows := [][]string{{label}}
	for _, f := range sorted {
		row := []string{f.Path}
		if before {
			row = append(row, contentHash(f.Before))
		}
		if after {
			row = append(row, contentHash(f.After))
		}
		rows = append(rows, row)
	}
	raw, _ := json.Marshal(rows) // [][]string cannot fail
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
