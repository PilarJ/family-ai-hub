package domain

import (
	"slices"
	"strings"
	"time"
)

type Profile string

const (
	ProfileAdult   Profile = "adult"
	ProfileChild   Profile = "child"
	ProfileVoice   Profile = "voice" // shared microphone, never a person
	ProfileService Profile = "service"
	ProfilePanel   Profile = "panel" // shared wall panel (Home Assistant), never a person
)

type Principal struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"` // human | service
	Profile     Profile `json:"profile"`
	Name        string  `json:"name"` // unique login slug
	DisplayName string  `json:"display_name"`
	IsOwner     bool    `json:"is_owner"` // may administer the installation, NOT read others' data
	Status      string  `json:"status"`   // active | disabled
	// AllowedTools further restricts the profile's defaults. nil = defaults.
	AllowedTools []string   `json:"allowed_tools,omitempty"`
	RevokedAt    *time.Time `json:"revoked_at,omitempty"`
}

type SpaceKind string

const (
	SpacePrivate SpaceKind = "private"
	SpaceParents SpaceKind = "parents"
	SpaceFamily  SpaceKind = "family"
	SpaceHome    SpaceKind = "home"
	SpaceChild   SpaceKind = "child"
	SpaceWork    SpaceKind = "work"
	// SpaceVoice is virtual: the subset of family records with voice_allowed.
	SpaceVoice SpaceKind = "voice"
)

type Space struct {
	ID           string    `json:"id"`
	Kind         SpaceKind `json:"kind"`
	Slug         string    `json:"slug"` // private:<name>, parents, family, home, child:<name>, work
	Name         string    `json:"name"`
	CloudConsent bool      `json:"cloud_consent"`
}

type Role string

const (
	RoleOwner       Role = "owner"        // private: read+write
	RoleParent      Role = "parent"       // parents, family: read+write
	RoleMember      Role = "member"       // family (child): read, propose
	RoleVoice       Role = "voice"        // family (microphone): read voice_allowed only
	RolePanel       Role = "panel"        // family (wall panel): read what is published for it
	RoleHomeAdmin   Role = "home_admin"   // home: read+write, create and approve changes
	RoleHomeReader  Role = "home_reader"  // home: read
	RoleGuardian    Role = "guardian"     // child: read+write
	RoleChildReader Role = "child_reader" // child: read
	RoleChildEditor Role = "child_editor" // child: read+write
	RoleWorkReader  Role = "work_reader"  // work: read
)

// rolesBySpace is the closed list of valid role assignments.
var rolesBySpace = map[SpaceKind][]Role{
	SpacePrivate: {RoleOwner},
	SpaceParents: {RoleParent},
	SpaceFamily:  {RoleParent, RoleMember, RoleVoice, RolePanel},
	SpaceHome:    {RoleHomeAdmin, RoleHomeReader},
	SpaceChild:   {RoleGuardian, RoleChildReader, RoleChildEditor},
	SpaceWork:    {RoleWorkReader},
}

func ValidRole(kind SpaceKind, role Role) bool { return slices.Contains(rolesBySpace[kind], role) }

type Access struct {
	Space Space `json:"space"`
	Role  Role  `json:"role"`
}

func (a Access) CanWrite() bool {
	switch a.Role {
	case RoleOwner, RoleParent, RoleHomeAdmin, RoleGuardian, RoleChildEditor:
		return true
	}
	return false
}
func (a Access) CanPropose() bool { return a.Role == RoleMember }
func (a Access) VoiceOnly() bool  { return a.Role == RoleVoice }

// PublishedOnly marks shared devices: they read only what was published for them.
func (a Access) PublishedOnly() bool { return a.Role == RoleVoice || a.Role == RolePanel }

// SharedDevice is a microphone or a panel: nobody in particular uses it.
func (p Principal) SharedDevice() bool { return p.Profile == ProfileVoice || p.Profile == ProfilePanel }

// Identity is the verified caller. It is built only from a verified credential,
// freshly from the database for every request (there is no authorization cache).
type Identity struct {
	Principal      Principal
	ConnectionID   string
	ConnectionKind ConnectionKind
	Access         []Access // only active memberships
	// Aloud: what is read may be said aloud or shown to everybody, so records
	// marked quiet are left out also where the person reads them.
	Aloud bool
}

const (
	ToolWhoami       = "whoami"
	ToolMemorySearch = "memory_search"
	ToolMemorySave   = "memory_save"
	ToolMemoryUpdate = "memory_update"
	ToolTaskCreate   = "task_create"
	ToolTaskGet      = "task_get"
	ToolTaskList     = "task_list"
	ToolHomeRead     = "home_read"
	ToolWorkInvoices = "work_invoice_summary" // exists only in the work realm
)

var profileTools = map[Profile][]string{
	ProfileAdult:   {ToolWhoami, ToolMemorySearch, ToolMemorySave, ToolMemoryUpdate, ToolTaskCreate, ToolTaskGet, ToolTaskList, ToolHomeRead, ToolWorkInvoices},
	ProfileChild:   {ToolWhoami, ToolMemorySearch, ToolMemorySave},
	ProfileVoice:   {ToolWhoami, ToolMemorySearch, ToolHomeRead},
	ProfileService: {ToolWhoami},
	ProfilePanel:   {ToolWhoami},
}

// CanUseTool applies the profile defaults and the per-principal restriction.
// A restriction can only narrow the defaults.
func (id *Identity) CanUseTool(tool string) bool {
	if !slices.Contains(profileTools[id.Principal.Profile], tool) && !moduleTools[id.Principal.Profile][tool] {
		return false
	}
	return id.Principal.AllowedTools == nil || slices.Contains(id.Principal.AllowedTools, tool)
}

// CanReadWork is the right to the company overview: an explicit work grant and
// the overview tool itself. The profile alone is not enough.
func (id *Identity) CanReadWork() bool {
	return id.CanUseTool(ToolWorkInvoices) &&
		slices.ContainsFunc(id.Access, func(a Access) bool { return a.Space.Kind == SpaceWork })
}

// ResolveSpace turns a user supplied space name into an access grant.
// "private" and "child" are resolved to the caller's own space. "voice" yields
// the family grant with role voice. Unknown and inaccessible are both ErrNotFound.
func (id *Identity) ResolveSpace(name string) (Access, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		name = string(SpacePrivate)
	}
	var match []Access
	for _, a := range id.Access {
		switch {
		case a.Space.Slug == name:
			return a, nil
		case name == string(SpaceVoice) && a.Space.Kind == SpaceFamily:
			return Access{Space: a.Space, Role: RoleVoice}, nil
		case string(a.Space.Kind) == name:
			match = append(match, a)
		}
	}
	if len(match) == 1 {
		return match[0], nil
	}
	return Access{}, ErrNotFound
}

// RoleIn returns the caller's grant for a space ID.
func (id *Identity) RoleIn(spaceID string) (Access, bool) {
	for _, a := range id.Access {
		if a.Space.ID == spaceID {
			return a, true
		}
	}
	return Access{}, false
}

type ConnectionKind string

const (
	ConnOAuth   ConnectionKind = "oauth"
	ConnPAT     ConnectionKind = "pat" // personal token for local clients, private listener only
	ConnSession ConnectionKind = "session"
)

// Audience separates credentials of the two listeners: a token issued for one
// is not accepted by the other.
type Audience string

const (
	AudiencePrivate Audience = "private"
	AudiencePublic  Audience = "public"
)

type Connection struct {
	ID          string         `json:"id"`
	PrincipalID string         `json:"principal_id"`
	Kind        ConnectionKind `json:"kind"`
	ClientName  string         `json:"client_name"`
	Audience    Audience       `json:"audience"`
	CreatedAt   time.Time      `json:"created_at"`
	LastUsedAt  *time.Time     `json:"last_used_at,omitempty"`
	RevokedAt   *time.Time     `json:"revoked_at,omitempty"`
}

// The panel gate marks what it passes to the private listener. A marked request
// is taken from the token of a panel account only, so forging the mark gains
// nothing.
const (
	PanelGateHeader = "X-Familyhub-Gate"
	PanelGateValue  = "panel"
)
