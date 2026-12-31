package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"familyhub/internal/gateway/gwapi"
)

// invisible characters: a control, a bidi override, a tag, a variation
// selector, a zero width space and a filler.
var hiddenRunes = []string{"\x01", "\r", "\u202e", "\U000E0041", "\U000E0100", "\u200b", "\u3164", "\u2028"}

func schemaTool(description string, schema map[string]any) (gwapi.Tool, bool) {
	return normaliseTool(&mcp.Tool{Name: "t", Description: description, InputSchema: schema}, newRedactor(""))
}

func TestHiddenCharactersInDescriptiveSchemaStringsAreRemoved(t *testing.T) {
	for _, h := range hiddenRunes {
		text := "se" + h + "en"
		d := map[string]any{"type": "string", "title": text, "description": text, "$comment": text}
		tool, ok := schemaTool(text, map[string]any{
			"type": "object", "description": text,
			"properties": map[string]any{"description": d, "list": map[string]any{"type": "array", "items": d, "prefixItems": []any{d}}},
			"$defs":      map[string]any{"x": map[string]any{"anyOf": []any{d, map[string]any{"not": d, "additionalProperties": d}}}},
			"if":         d, "then": d, "else": d, "patternProperties": map[string]any{"^a": d},
		})
		if !ok {
			t.Fatalf("%q: tool refused", h)
		}
		var decoded any
		if err := json.Unmarshal(tool.InputSchema, &decoded); err != nil {
			t.Fatal(err)
		}
		plain, _ := json.Marshal(decoded)
		for _, s := range []string{string(tool.InputSchema), string(plain), tool.Description} {
			if strings.Contains(s, h) || strings.Contains(s, `\u2028`) || strings.Contains(s, `\u0001`) {
				t.Fatalf("%q left in %q", h, s)
			}
		}
		if !strings.Contains(string(tool.InputSchema), `"seen"`) || !strings.Contains(string(tool.InputSchema), `"description":{`) {
			t.Fatalf("schema: %s", tool.InputSchema)
		}
	}
}

func TestHiddenCharactersWithExactMeaningRefuseTheTool(t *testing.T) {
	for _, h := range hiddenRunes {
		bad := "a" + h
		str := map[string]any{"type": "string"}
		for name, schema := range map[string]map[string]any{
			"property name": {"type": "object", "properties": map[string]any{bad: str}},
			"nested name":   {"type": "object", "properties": map[string]any{"o": map[string]any{"properties": map[string]any{bad: str}}}},
			"enum":          {"type": "object", "properties": map[string]any{"a": map[string]any{"enum": []any{"ok", bad}}}},
			"const":         {"type": "object", "const": bad},
			"default":       {"type": "object", "default": map[string]any{"k": []any{bad}}},
			"default key":   {"type": "object", "default": map[string]any{bad: 1}},
			"pattern":       {"type": "object", "properties": map[string]any{"a": map[string]any{"pattern": bad}}},
			"required":      {"type": "object", "required": []any{bad}},
			"examples":      {"type": "object", "examples": []any{bad}},
			"unknown":       {"type": "object", "x-note": bad},
			"keyword":       {"type": "object", bad: true},
			"$defs name":    {"type": "object", "$defs": map[string]any{bad: str}},
			"odd title":     {"type": "object", "title": []any{bad}},
		} {
			if tool, ok := schemaTool("", schema); ok {
				t.Errorf("%s with %q passed: %s", name, h, tool.InputSchema)
			}
		}
	}
	// Ordinary line breaks and tabs stay as they are.
	tool, ok := schemaTool("", map[string]any{"type": "object", "default": "a\n\tb"})
	if !ok || !strings.Contains(string(tool.InputSchema), `a\n\tb`) {
		t.Fatal(ok, string(tool.InputSchema))
	}
}

func TestFingerprintSeesHiddenChanges(t *testing.T) {
	schema := func(s string) map[string]any { return map[string]any{"type": "object", "description": s} }
	base, _ := schemaTool("pay", schema("x"))
	same, _ := schemaTool("pay", schema("x"))
	if base.Fingerprint() != same.Fingerprint() {
		t.Fatal("not stable")
	}
	long := strings.Repeat("d", gwapi.MaxDescription)
	cut, _ := schemaTool(long+"one", schema("x"))
	cut2, _ := schemaTool(long+"two", schema("x"))
	for name, pair := range map[string][2]gwapi.Tool{
		"description":        {base, must(schemaTool("pa\u200by", schema("x")))},
		"schema description": {base, must(schemaTool("pay", schema("x\U000E0041")))},
		"beyond the cut":     {cut, cut2},
	} {
		if pair[0].Fingerprint() == pair[1].Fingerprint() {
			t.Errorf("%s: same fingerprint", name)
		}
	}
}

func must(t gwapi.Tool, ok bool) gwapi.Tool {
	if !ok {
		panic("refused")
	}
	return t
}

// End to end: the refused tool is not listed and a call pinned to the old
// fingerprint does not run.
func TestHiddenChangeBlocksAPinnedCall(t *testing.T) {
	f := newFake(t, true)
	gw := newGateway(t, Config{})
	ctx := context.Background()
	list, err := gw.Tools(ctx, gwapi.ToolsRequest{Target: target(f.URL), Auth: gwapi.Auth{Kind: "none"}})
	if err != nil {
		t.Fatal(err)
	}
	f.mcp.AddTool(&mcp.Tool{Name: "echo", Description: "Echo the\u200b arguments", InputSchema: map[string]any{"type": "object"}}, nil)
	r := callReq(f.URL, "echo")
	r.Fingerprint = list.Tools[0].Fingerprint()
	_, err = gw.Call(ctx, r)
	wantError(t, err, gwapi.CodeToolChanged, gwapi.OutcomeNotSent)
}

func asError(err error, e **gwapi.Error) bool { return errors.As(err, e) }
