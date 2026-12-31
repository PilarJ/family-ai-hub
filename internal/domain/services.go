package domain

import (
	"context"
	"io"
	"time"
)

// Service contracts. REST, MCP, web UI and CLI all go through these, so the
// authorization rules live in exactly one place: the implementation. Every
// method taking *Identity checks both tool-independent space rights and object
// visibility before searching, ranking, counting or loading.

type Authenticator interface {
	// Authenticate verifies a bearer or session token for the given listener.
	// It always reads current grants; revocation is effective immediately.
	Authenticate(ctx context.Context, token string, aud Audience) (*Identity, error)
}

type Memories interface {
	Search(ctx context.Context, id *Identity, q MemoryQuery) (MemoryPage, error)
	Get(ctx context.Context, id *Identity, memoryID string) (Memory, error)
	Save(ctx context.Context, id *Identity, in MemoryInput) (Memory, error)
	Update(ctx context.Context, id *Identity, memoryID string, p MemoryPatch) (Memory, error)
	Delete(ctx context.Context, id *Identity, memoryID string, version int) error
	Share(ctx context.Context, id *Identity, memoryID string, in ShareInput) (Memory, error)
	// Recipients returns display names of principals who would read a record there.
	Recipients(ctx context.Context, id *Identity, space string, voice bool) ([]string, error)
	// DecideProposed accepts or discards a child's suggestion (parents only).
	// version is the one the parent saw, else ErrVersionConflict.
	DecideProposed(ctx context.Context, id *Identity, memoryID string, version int, accept bool) error
	AddAttachment(ctx context.Context, id *Identity, memoryID, filename, contentType string, r io.Reader) (Attachment, error)
	ListAttachments(ctx context.Context, id *Identity, memoryID string) ([]Attachment, error)
	GetAttachment(ctx context.Context, id *Identity, attachmentID string) (Attachment, []byte, error)
	// Export streams every record the caller can read as JSON lines.
	Export(ctx context.Context, id *Identity, w io.Writer) error
}

type Tasks interface {
	// Create returns created=false for an idempotent repeat.
	Create(ctx context.Context, id *Identity, in TaskInput) (t Task, created bool, err error)
	Get(ctx context.Context, id *Identity, taskID string) (Task, error)
	List(ctx context.Context, id *Identity, q TaskQuery) (TaskPage, error)
	Events(ctx context.Context, id *Identity, taskID string) ([]TaskEvent, error)
	Cancel(ctx context.Context, id *Identity, taskID string) (Task, error)
	// ProposalByApprovalToken resolves the one-time path; the caller must be
	// logged in with a session and hold home_admin.
	ProposalByApprovalToken(ctx context.Context, id *Identity, token string) (Task, Proposal, error)
	// Decide requires a web session identity (never a PAT or OAuth client) and
	// the fingerprint the user actually saw.
	Decide(ctx context.Context, id *Identity, proposalID, fingerprint string, approve bool) (Task, error)
	// ResolveRollback records that the owner recovered the target manually.
	ResolveRollback(ctx context.Context, id *Identity, taskID, note string) (Task, error)
}

type WorkQueue interface {
	AuthenticateNode(ctx context.Context, token string) (*Node, error)
	Claim(ctx context.Context, n *Node, req ClaimRequest) (*Assignment, error) // nil = nothing to do
	Heartbeat(ctx context.Context, n *Node, taskID string, req HeartbeatRequest) (HeartbeatResponse, error)
	// Start confirms the first write of a deployment: ErrApprovalInvalid when
	// the decision no longer holds at this moment.
	Start(ctx context.Context, n *Node, taskID string, req StartRequest) error
	Complete(ctx context.Context, n *Node, taskID string, res WorkResult) error
	// Sweep expires deadlines, proposals and leases. Called periodically by serve.
	Sweep(ctx context.Context) error
}

type NodeAdmin interface {
	CreateNode(ctx context.Context, n Node) (created Node, token string, err error)
	ListNodes(ctx context.Context) ([]Node, error)
	RevokeNode(ctx context.Context, name string) error
}

type Home interface {
	Read(ctx context.Context, id *Identity, alias string) (HomeState, error)
	// Aliases lists what the caller may read (labels only, no HA round trip).
	Aliases(ctx context.Context, id *Identity) ([]HomeState, error)
}

// Accounts is the administration of people, spaces and connections. Methods
// taking an actor require actor.Principal.IsOwner unless stated otherwise; the
// CLI passes nil, which means "host administrator".
type Accounts interface {
	CreatePrincipal(ctx context.Context, actor *Identity, in NewPrincipal) (Principal, error)
	ListPrincipals(ctx context.Context, actor *Identity) ([]Principal, error)
	SetPrincipalStatus(ctx context.Context, actor *Identity, name, status string) error
	SetAllowedTools(ctx context.Context, actor *Identity, name string, tools []string) error
	Grant(ctx context.Context, actor *Identity, principal, space string, role Role) error
	RevokeGrant(ctx context.Context, actor *Identity, principal, space string) error
	ListSpaces(ctx context.Context, actor *Identity) ([]SpaceMembers, error)
	// SetCloudConsent: owner role in the space decides for private, a parent for
	// parents/family/child, home_admin for home. Not an installation-owner right.
	SetCloudConsent(ctx context.Context, actor *Identity, space string, consent bool) error
	// CreateInvite returns the one-time token (shown once, stored hashed).
	CreateInvite(ctx context.Context, actor *Identity, principal string, ttl time.Duration) (token string, expires time.Time, err error)
	// ListConnections and RevokeConnection work on the caller's own connections;
	// the owner may also revoke (not use) others'.
	ListConnections(ctx context.Context, actor *Identity, principal string) ([]Connection, error)
	RevokeConnection(ctx context.Context, actor *Identity, connectionID string) error
	// CreatePAT issues a personal token valid on the private listener only.
	CreatePAT(ctx context.Context, actor *Identity, principal, name string) (token string, c Connection, err error)
}

type NewPrincipal struct {
	Name        string  `json:"name"`
	DisplayName string  `json:"display_name"`
	Profile     Profile `json:"profile"`
	IsOwner     bool    `json:"is_owner"`
	// HomeRole is empty, home_reader or home_admin (adults only).
	HomeRole Role `json:"home_role,omitempty"`
	// Guardians are names of adults assigned to a child profile.
	Guardians []string `json:"guardians,omitempty"`
	// ChildCanWrite makes the child an editor of its own space.
	ChildCanWrite bool `json:"child_can_write,omitempty"`
}

type SpaceMembers struct {
	Space   Space `json:"space"`
	Members []struct {
		Name string `json:"name"`
		Role Role   `json:"role"`
	} `json:"members"`
}

// Sessions is the browser login used by the web UI and the OAuth consent page.
type Sessions interface {
	// Login verifies a local password. Generic ErrUnauthorized on any mismatch,
	// ErrRateLimited after repeated failures.
	Login(ctx context.Context, name, password string, aud Audience) (token string, id *Identity, err error)
	InviteInfo(ctx context.Context, inviteToken string) (Principal, error)
	// AcceptInvite consumes the invite, sets the local password and logs in.
	AcceptInvite(ctx context.Context, inviteToken, password string, aud Audience) (token string, id *Identity, err error)
	Logout(ctx context.Context, sessionToken string) error
}

type AuditEvent struct {
	PrincipalID   string    `json:"principal_id,omitempty"`
	ConnectionID  string    `json:"connection_id,omitempty"`
	NodeID        string    `json:"node_id,omitempty"`
	Operation     string    `json:"operation"` // e.g. memory.save, task.approve
	ObjectType    string    `json:"object_type,omitempty"`
	ObjectID      string    `json:"object_id,omitempty"`
	Outcome       string    `json:"outcome"` // ok | error code
	At            time.Time `json:"at"`
	CorrelationID string    `json:"correlation_id,omitempty"`
}
