// Package gwapi is the contract between the api and the gateway: the wire types
// of the gateway endpoints and a client for them. The api is the only caller.
package gwapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"familyhub/internal/gateway/oauth"
)

// Endpoint paths. All are POST with a JSON body and the gateway key as bearer.
const (
	PathTools    = "/v1/tools"
	PathCall     = "/v1/call"
	PathDiscover = "/v1/oauth/discover"
	PathRegister = "/v1/oauth/register"
	PathExchange = "/v1/oauth/exchange"
	PathRefresh  = "/v1/oauth/refresh"
	PathRevoke   = "/v1/oauth/revoke"
)

// Limits shared by both sides.
const (
	MaxArguments    = 256 << 10
	MaxRequest      = 384 << 10 // arguments plus target and credential
	MaxAnswer       = 1 << 20
	MaxTools        = 128
	MaxDescription  = 4 << 10
	MaxSchema       = 32 << 10
	DefaultTimeout  = 30  // seconds
	MaxTimeout      = 120 // seconds
	PerServerCalls  = 4
	MaxListResponse = 6 << 20
)

// Target kinds.
const (
	KindRemote = "remote" // a server at its own address
	KindApp    = "app"    // a local app on its own container network
)

// Target says which server to talk to.
type Target struct {
	// ServerID groups concurrency limits and the circuit breaker; use the row id.
	ServerID string `json:"server_id,omitempty"`
	Kind     string `json:"kind"`
	URL      string `json:"url"`
	// AllowPrivate is the owner's permission to reach a local address, and to
	// use plain HTTP, for exactly the host and port of URL. Apps imply it.
	AllowPrivate bool `json:"allow_private,omitempty"`
	// Bridged: the Hub's bridge answers for the program, so its RefusedHeader
	// can be believed. Never for a server that answers HTTP itself.
	Bridged bool `json:"bridged,omitempty"`
	// TimeoutSeconds is 30 when zero and at most 120.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// Authentication kinds.
const (
	AuthNone   = "none"
	AuthBearer = "bearer"
	AuthHeader = "header"
	AuthOAuth  = "oauth" // Token is the access token
)

// Auth is the credential for this one request.
type Auth struct {
	Kind   string `json:"kind"`
	Token  string `json:"token,omitempty"`
	Header string `json:"header,omitempty"`
	Value  string `json:"value,omitempty"`
}

// ToolsRequest lists the tools of a server.
type ToolsRequest struct {
	Target Target `json:"target"`
	Auth   Auth   `json:"auth"`
}

// Tool is a tool as the foreign server describes it, normalised. Everything in
// it is untrusted text.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
	// SourceDigest covers the server's definition before hidden characters were
	// removed and long texts cut.
	SourceDigest string `json:"source_digest,omitempty"`
	// The server's hints. The owner decides the class of a tool, not these.
	ReadOnlyHint    bool `json:"read_only_hint,omitempty"`
	DestructiveHint bool `json:"destructive_hint,omitempty"`
}

// Fingerprint identifies the name, description and inputs of a tool, both as
// shown and as the server sent them. A changed
// fingerprint disables the tool until the owner approves it again.
func (t Tool) Fingerprint() string {
	var schema any
	d := json.NewDecoder(bytes.NewReader(t.InputSchema))
	d.UseNumber()
	_ = d.Decode(&schema)
	raw, _ := json.Marshal([]any{t.Name, t.Description, schema, t.SourceDigest}) // map keys are sorted
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ToolsResponse is the listing. Truncated means the server has more than
// MaxTools; Skipped counts tools with an unusable name or schema.
type ToolsResponse struct {
	Tools     []Tool `json:"tools"`
	Truncated bool   `json:"truncated,omitempty"`
	Skipped   int    `json:"skipped,omitempty"`
}

// CallRequest calls one tool. The api has already checked the permission.
type CallRequest struct {
	Target    Target          `json:"target"`
	Auth      Auth            `json:"auth"`
	Tool      string          `json:"tool"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// Fingerprint, when set, must still match the tool the server lists, or
	// nothing is called (code tool_changed).
	Fingerprint string `json:"fingerprint,omitempty"`
}

// Content is one block of an answer: text, image, audio or resource_link.
// Embedded text resources arrive as text.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     []byte `json:"data,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	URI      string `json:"uri,omitempty"`
	Name     string `json:"name,omitempty"`
}

// CallResponse is the answer of a tool: untrusted data.
type CallResponse struct {
	Content    []Content       `json:"content"`
	Structured json.RawMessage `json:"structured,omitempty"`
	// IsError means the tool ran and reported a failure.
	IsError bool `json:"is_error,omitempty"`
	// Truncated means something was cut or left out to fit MaxAnswer.
	Truncated bool `json:"truncated,omitempty"`
}

// The OAuth requests carry the MCP server the authorization belongs to: for its
// limits and the owner's permission to reach a local address.

// DiscoverRequest finds the authorization server of the target.
type DiscoverRequest struct {
	Target Target `json:"target"`
	// AllowWiderResource is the owner's confirmation that tokens may be valid
	// for a parent of the server's address.
	AllowWiderResource bool `json:"allow_wider_resource,omitempty"`
}

// RegisterRequest asks for dynamic client registration.
type RegisterRequest struct {
	Target Target `json:"target"`
	oauth.RegisterRequest
}

// ExchangeRequest trades an authorization code for tokens.
type ExchangeRequest struct {
	Target Target `json:"target"`
	oauth.ExchangeRequest
}

// RefreshRequest renews an access token.
type RefreshRequest struct {
	Target Target `json:"target"`
	oauth.RefreshRequest
}

// RevokeRequest revokes a token.
type RevokeRequest struct {
	Target Target `json:"target"`
	oauth.RevokeRequest
}

// RevokeResponse is false when the server offers no revocation.
type RevokeResponse struct {
	Revoked bool `json:"revoked"`
}

// Error codes. The OAuth codes of the oauth package are passed through as well.
const (
	CodeInvalidRequest = "invalid_request"
	CodeUnauthorized   = "unauthorized"    // wrong gateway key
	CodeBlockedTarget  = "blocked_target"  // address not allowed
	CodeInsecureTarget = "insecure_target" // https required
	CodeAuthRequired   = "auth_required"   // the server answered 401
	CodeForbidden      = "forbidden"       // the server answered 403
	CodeRedirect       = "redirect"        // redirects are not followed
	CodeTimeout        = "timeout"
	CodeUnreachable    = "unreachable"
	CodeUpstream       = "upstream_error" // broken or nonsensical answer
	CodeTooLarge       = "too_large"
	CodeRejected       = "rejected" // the server refused the call with a protocol error
	CodeNeedsInput     = "needs_input"
	CodeToolChanged    = "tool_changed"
	CodeBusy           = "busy"
	CodeCircuitOpen    = "circuit_open"
	CodeCanceled       = "canceled"
	CodeGatewayDown    = "gateway_unavailable" // set by the client only
)

// What became of a tool call that ended in an error.
const (
	OutcomeNotSent  = "not_sent" // the tool certainly did not run
	OutcomeRejected = "rejected" // the server answered with a protocol error
	OutcomeUnknown  = "unknown"  // it may have run: never repeat it automatically
)

// Error is a failed request. Message is Czech text for people; it never contains
// anything the foreign server sent.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Outcome string `json:"outcome"`
}

func (e *Error) Error() string { return e.Message + " (" + e.Code + ")" }

// ErrorBody is the JSON of a non-200 answer.
type ErrorBody struct {
	Error Error `json:"error"`
}

// The bridge of a local app marks its own refusal of a request, which never
// reached the program, with status 503 and this header. The program speaks
// JSON-RPC inside the bridge and can set neither.
const (
	RefusedHeader     = "Hub-Refused"
	RefusedBusy       = "busy"
	RefusedNotRunning = "not-running"
)
