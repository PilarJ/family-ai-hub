package mcpapi

import (
	"context"

	"familyhub/internal/domain"
	"familyhub/internal/ops"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The tools of the family modules come from their operations (package ops),
// which check the caller's rights themselves on every call.

func (a *api) moduleOps(ctx context.Context, id *domain.Identity) []ops.Op {
	var out []ops.Op
	for _, o := range a.cfg.Modules.Offered(ctx, id) {
		if !o.SelfOnly {
			out = append(out, o)
		}
	}
	return out
}

func moduleTool(o ops.Op) *mcp.Tool {
	ann := mcp.ToolAnnotations{Title: o.Title, DestructiveHint: no, OpenWorldHint: no}
	switch {
	case o.Kind == ops.Read:
		ann.ReadOnlyHint, ann.IdempotentHint = true, true
	case o.Destructive:
		ann.DestructiveHint = yes()
	}
	return &mcp.Tool{Name: o.Name, Title: o.Title, Description: o.Description, InputSchema: o.Input, Annotations: &ann}
}

func (a *api) moduleHandler(name string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		ctx, cancel := context.WithTimeout(ctx, hubToolTimeout)
		defer cancel()
		res, err := a.cfg.Modules.Do(ctx, domain.IdentityFrom(ctx), name, req.Params.Arguments)
		if err != nil {
			return toolError(ctx, name, err), nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: res.Text}}, StructuredContent: res.Data}, nil
	}
}
