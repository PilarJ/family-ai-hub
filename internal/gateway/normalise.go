package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/invisible"
)

// clean makes untrusted text safe to store and show. Controls are removed
// first, so they cannot split the credential past the redaction. strict also
// removes the invisible format characters, which would hide text from the owner
// who approves a description, and writes look-alike spaces as plain ones.
func clean(s string, secret *redactor, limit int, strict bool) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r != '\n' && r != '\t' && unicode.IsControl(r) || strict && invisible.Rune(r):
			return -1
		case strict && invisible.Blank(r):
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	return cut(secret.apply(s), limit)
}

func cut(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func toolName(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsFunc(name, func(r rune) bool {
		return !(strings.ContainsRune("_-./:", r) || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	})
}

func encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if e.Encode(v) != nil {
		return nil
	}
	return bytes.TrimSpace(b.Bytes())
}

// listTools pages through the listing and stops at the limit.
func listTools(ctx context.Context, cs *mcp.ClientSession, secret *redactor) (*gwapi.ToolsResponse, error) {
	out := &gwapi.ToolsResponse{Tools: []gwapi.Tool{}}
	seen := map[string]bool{}
	cursor := ""
	for page := 0; ; page++ {
		res, err := cs.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if res == nil {
			return nil, errors.New("empty listing")
		}
		for _, t := range res.Tools {
			if len(out.Tools) == gwapi.MaxTools {
				out.Truncated = true
				return out, nil
			}
			tool, ok := normaliseTool(t, secret)
			if !ok || seen[tool.Name] {
				out.Skipped++
				continue
			}
			seen[tool.Name] = true
			out.Tools = append(out.Tools, tool)
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if page == maxPages || res.NextCursor == cursor {
			out.Truncated = true
			return out, nil
		}
		cursor = res.NextCursor
	}
}

func normaliseTool(t *mcp.Tool, secret *redactor) (gwapi.Tool, bool) {
	// The name is sent back to the server, so it cannot be altered.
	if t == nil || !toolName(t.Name) || secret.found(t.Name) {
		return gwapi.Tool{}, false
	}
	if _, object := t.InputSchema.(map[string]any); !object {
		return gwapi.Tool{}, false
	}
	decoded, ok := decode(encode(t.InputSchema))
	if !ok {
		return gwapi.Tool{}, false
	}
	// Over the text before anything was removed or cut, so no change of the
	// server's definition goes unnoticed; without the credential, so members
	// see the same tool.
	source := sha256.Sum256(encode([]any{t.Name, secret.replace(t.Description), walk(decoded, secret.replace)}))
	fresh, _ := decode(encode(t.InputSchema))
	schema, ok := cleanSchema(fresh, secret)
	if !ok || len(schema) > gwapi.MaxSchema {
		return gwapi.Tool{}, false
	}
	out := gwapi.Tool{Name: t.Name, Description: clean(t.Description, secret, gwapi.MaxDescription, true),
		InputSchema: schema, SourceDigest: hex.EncodeToString(source[:])}
	if a := t.Annotations; a != nil {
		out.ReadOnlyHint = a.ReadOnlyHint
		out.DestructiveHint = a.DestructiveHint != nil && *a.DestructiveHint
	}
	return out, true
}

func matches(list *gwapi.ToolsResponse, name, fingerprint string) bool {
	for _, t := range list.Tools {
		if t.Name == name {
			return t.Fingerprint() == fingerprint
		}
	}
	return false
}

// normalise keeps the known kinds of content and fits them into MaxAnswer.
func normalise(res *mcp.CallToolResult, secret *redactor) *gwapi.CallResponse {
	out := &gwapi.CallResponse{Content: []gwapi.Content{}, IsError: res.IsError}
	left := gwapi.MaxAnswer - 1024
	add := func(c gwapi.Content) {
		size := len(encode(c))
		for size > left && c.Type == "text" && c.Text != "" {
			c.Text = cut(c.Text, len(c.Text)/2)
			size = len(encode(c))
			out.Truncated = true
		}
		if size > left || len(out.Content) >= 256 {
			out.Truncated = true
			return
		}
		left -= size
		out.Content = append(out.Content, c)
	}
	text := func(s string) gwapi.Content {
		return gwapi.Content{Type: "text", Text: clean(s, secret, gwapi.MaxAnswer, false)}
	}
	short := func(s string) string { return clean(s, secret, 2048, true) }
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			add(text(c.Text))
		case *mcp.ImageContent:
			if secret.found(string(c.Data)) {
				out.Truncated = true
				continue
			}
			add(gwapi.Content{Type: "image", Data: c.Data, MIMEType: short(c.MIMEType)})
		case *mcp.AudioContent:
			if secret.found(string(c.Data)) {
				out.Truncated = true
				continue
			}
			add(gwapi.Content{Type: "audio", Data: c.Data, MIMEType: short(c.MIMEType)})
		case *mcp.ResourceLink:
			add(gwapi.Content{Type: "resource_link", URI: short(c.URI), Name: short(c.Name), MIMEType: short(c.MIMEType)})
		case *mcp.EmbeddedResource:
			if c.Resource != nil && c.Resource.Text != "" {
				add(text(c.Resource.Text))
			} else {
				out.Truncated = true // binary resources are left out
			}
		default:
			out.Truncated = true
		}
	}
	if res.StructuredContent != nil {
		decoded, ok := decode(encode(res.StructuredContent))
		raw := encode(walk(decoded, func(s string) string { return clean(s, secret, len(s)*4+len(redacted), false) }))
		if !ok || len(raw) > left || !json.Valid(raw) {
			out.Truncated = true
		} else {
			out.Structured = raw
		}
	}
	return out
}
