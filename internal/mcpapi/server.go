// Package mcpapi exposes the hub tools over stateless streamable HTTP. The
// caller's identity comes only from the request context (domain.IdentityFrom),
// put there by the authentication middleware for every single request.
package mcpapi

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/ops"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type Config struct {
	Version  string
	Memories domain.Memories
	Tasks    domain.Tasks
	Home     domain.Home
	// WorkInvoices is set only in the work realm, which then offers nothing but
	// whoami, the invoice summary and the tasks that order one.
	WorkInvoices InvoiceSummarizer
	Demo         bool
	// Parts tells which optional parts are on; nil means all.
	Parts func() domain.Parts
	// Foreign adds the tools of other servers the caller may use; never set in
	// the work realm.
	Foreign ForeignTools
	// Modules are the operations of the family modules; never set in the work realm.
	Modules *ops.Runner
	// Location is the zone for local times in tool results; nil = Europe/Prague.
	Location *time.Location
}

const maxRequestBytes = 256 << 10

type api struct {
	cfg Config

	mu      sync.Mutex
	servers map[serverKey]*mcp.Server
}

// serverKey must never contain identity data: one server is shared by every
// caller with the same key.
type serverKey struct {
	voice bool
	tools string
	parts domain.Parts
}

// New returns the handler for /mcp. It must sit behind authentication.
func New(cfg Config) http.Handler {
	if cfg.Location == nil {
		loc, err := time.LoadLocation("Europe/Prague")
		if err != nil {
			loc = time.UTC
		}
		cfg.Location = loc
	}
	a := &api{cfg: cfg, servers: map[serverKey]*mcp.Server{}}
	h := mcp.NewStreamableHTTPHandler(a.serverFor, &mcp.StreamableHTTPOptions{
		Stateless:           true,
		JSONResponse:        true,
		MaxRequestBodyBytes: maxRequestBytes,
		// Host and Origin are checked by httpapi against the configured base URL,
		// which also covers non-loopback deployments.
		DisableLocalhostProtection: true,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if domain.IdentityFrom(r.Context()) == nil {
			http.Error(w, domain.ErrUnauthorized.Message, http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

var (
	familyTools = []string{domain.ToolWhoami, domain.ToolMemorySearch, domain.ToolMemorySave, domain.ToolMemoryUpdate,
		domain.ToolTaskCreate, domain.ToolTaskGet, domain.ToolTaskList, domain.ToolHomeRead}
	workTools = []string{domain.ToolWhoami, domain.ToolWorkInvoices,
		domain.ToolTaskCreate, domain.ToolTaskGet, domain.ToolTaskList}
)

// ToolsFor lists the tools this identity is offered, in a fixed order.
func ToolsFor(id *domain.Identity, workRealm bool) []string {
	candidates := familyTools
	if workRealm {
		candidates = workTools
	}
	out := []string{}
	for _, name := range candidates {
		if mayUse(id, name, workRealm) {
			out = append(out, name)
		}
	}
	return out
}

// mayUse: in the work realm everything but whoami needs the right to the
// company overview, the tasks included.
func mayUse(id *domain.Identity, tool string, workRealm bool) bool {
	return id.CanUseTool(tool) && (!workRealm || tool == domain.ToolWhoami || id.CanReadWork())
}

func (a *api) serverFor(r *http.Request) *mcp.Server {
	id := domain.IdentityFrom(r.Context())
	if id == nil {
		return nil
	}
	parts := a.parts()
	tools := Offered(ToolsFor(id, a.cfg.WorkInvoices != nil), parts)
	for _, o := range a.moduleOps(r.Context(), id) {
		tools = append(tools, o.Name)
	}
	key := serverKey{voice: id.Principal.Profile == domain.ProfileVoice, tools: strings.Join(tools, ","), parts: parts}

	// A server with foreign tools belongs to one request and is never cached.
	if foreign := a.offered(r.Context(), id); len(foreign) > 0 {
		s := a.newServer(key.voice, tools, parts, foreignInstructions)
		for _, t := range foreign {
			a.addForeign(s, t)
		}
		return s
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.servers[key]; s != nil {
		return s
	}
	s := a.newServer(key.voice, tools, parts, "")
	a.servers[key] = s
	return s
}

func (a *api) parts() domain.Parts {
	if a.cfg.Parts == nil {
		return domain.AllParts
	}
	return a.cfg.Parts()
}

// Offered leaves out the tools of the parts that are switched off.
func Offered(tools []string, parts domain.Parts) []string {
	return slices.DeleteFunc(tools, func(name string) bool { return !parts.ToolOn(name) })
}

func (a *api) newServer(voice bool, tools []string, parts domain.Parts, more string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "family-hub", Title: i18n.T("Rodinný Hub"), Version: a.cfg.Version}, &mcp.ServerOptions{
		Instructions: instructions(voice, a.cfg.WorkInvoices != nil, tools) + more,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		// Tool lists differ by caller, so no shared cache may keep them.
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) { c.CacheScope, c.TTLMs = "private", 0 },
	})
	for _, def := range defsFor(a.cfg.WorkInvoices != nil) {
		if !slices.Contains(tools, def.name) {
			continue
		}
		tool := def.tool()
		if def.name == domain.ToolTaskCreate && a.cfg.WorkInvoices == nil {
			tool.InputSchema = withTaskTypes(def.input, parts)
		}
		s.AddTool(tool, a.handler(def))
	}
	if a.cfg.Modules != nil {
		for _, o := range a.cfg.Modules.Catalog.All() {
			if slices.Contains(tools, o.Name) {
				s.AddTool(moduleTool(o), a.moduleHandler(o.Name))
			}
		}
	}
	return s
}

func (a *api) handler(def toolDef) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx, cancel := context.WithTimeout(ctx, hubToolTimeout)
		defer cancel()
		id := domain.IdentityFrom(ctx)
		if id == nil {
			return toolError(ctx, def.name, domain.ErrUnauthorized), nil
		}
		// The cached server only shapes the list; the right to call is checked
		// against the identity loaded for this request.
		if !mayUse(id, def.name, a.cfg.WorkInvoices != nil) {
			return toolError(ctx, def.name, domain.ErrForbidden), nil
		}
		text, structured, err := def.run(a, ctx, id, req.Params.Arguments)
		if err != nil {
			return toolError(ctx, def.name, err), nil
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: text}},
			StructuredContent: structured,
		}, nil
	}
}

type toolFailure struct {
	Code          string `json:"code"`
	Message       string `json:"message"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

func toolError(ctx context.Context, tool string, err error) *mcp.CallToolResult {
	e := PublicError(ctx, "mcp "+tool, err)
	return &mcp.CallToolResult{
		IsError:           true,
		Content:           []mcp.Content{&mcp.TextContent{Text: i18n.T("Chyba (") + e.Code + "): " + e.Message}},
		StructuredContent: toolFailure{e.Code, e.Message, domain.CorrelationFrom(ctx)},
	}
}

// PublicError maps any error to what may leave the process and logs unexpected
// ones. Driver errors can quote row values, so only their code is logged.
func PublicError(ctx context.Context, op string, err error) *domain.Error {
	var public *domain.Error
	if errors.As(err, &public) {
		return public
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return domain.ErrUnavailable
	}
	attrs := []any{"operation", op, "correlation_id", domain.CorrelationFrom(ctx)}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		attrs = append(attrs, "sqlstate", pg.Code, "constraint", pg.ConstraintName)
	} else {
		attrs = append(attrs, "error_type", errorType(err))
	}
	slog.ErrorContext(ctx, "unexpected error", attrs...)
	return domain.ErrInternal
}

// decodeArgs rejects unknown arguments, so a made-up "user_id" fails loudly
// instead of looking as if it had been honoured.
func decodeArgs(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return domain.ErrInvalid.WithMessage(i18n.T("Neplatné parametry nástroje. Použijte jen parametry ze schématu; identitu určuje přihlášení, ne parametr."))
	}
	return nil
}
