package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// mcpConnect opens a client session against <base>/mcp with a bearer token.
func mcpConnect(ctx context.Context, base, token string, rt http.RoundTripper) (*mcp.ClientSession, error) {
	if rt == nil {
		rt = httpClient.Transport
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "hubtest", Version: "1"}, nil)
	return client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             strings.TrimRight(base, "/") + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token, rt}, Timeout: 20 * time.Second},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}, nil)
}

// toolCall returns the structured output (or the text) of a tool call and
// whether the server marked it as an error.
func toolCall(ctx context.Context, s *mcp.ClientSession, name string, args any) (raw string, isError bool, err error) {
	if args == nil {
		args = map[string]any{}
	}
	registerPrivate(args)
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", false, fmt.Errorf("MCP %s: call failed", name)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	if res.StructuredContent != nil {
		j, _ := json.Marshal(res.StructuredContent)
		b.Write(j)
	}
	return b.String(), res.IsError, nil
}

// toolOK calls a tool that must succeed and decodes its structured output.
func toolOK(ctx context.Context, s *mcp.ClientSession, name string, args, out any) (string, error) {
	if args == nil {
		args = map[string]any{}
	}
	registerPrivate(args)
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return "", fmt.Errorf("MCP %s: call failed", name)
	}
	if res.IsError {
		return "", fmt.Errorf("MCP %s: the tool returned an error", name)
	}
	if res.StructuredContent == nil {
		return "", fmt.Errorf("MCP %s: structured output is missing", name)
	}
	j, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return "", err
	}
	if out != nil {
		if err := json.Unmarshal(j, out); err != nil {
			return "", fmt.Errorf("MCP %s: unexpected output shape", name)
		}
	}
	return string(j), nil
}

func toolNames(ctx context.Context, s *mcp.ClientSession) ([]string, error) {
	res, err := s.ListTools(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("MCP tools/list failed")
	}
	var out []string
	for _, t := range res.Tools {
		out = append(out, t.Name)
	}
	return out, nil
}

// refusedTool requires the call to be turned down for a permission reason:
// the tool is not offered to this caller at all, or it answers "forbidden".
// A transport failure or any other error fails the check.
func refusedTool(ctx context.Context, s *mcp.ClientSession, name string, args any) error {
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		var wire *jsonrpc.Error
		if errors.As(err, &wire) && wire.Code == jsonrpc.CodeInvalidParams && strings.Contains(wire.Message, `unknown tool "`+name+`"`) {
			return nil
		}
		return fmt.Errorf("MCP %s: call failed, the refusal is not proven", name)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			b.WriteString(t.Text)
		}
	}
	if res.StructuredContent != nil {
		j, _ := json.Marshal(res.StructuredContent)
		b.Write(j)
	}
	return refused(b.String(), res.IsError, nil, "forbidden")
}
