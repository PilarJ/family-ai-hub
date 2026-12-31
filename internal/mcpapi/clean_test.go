package mcpapi

import (
	"encoding/json"
	"strings"
	"testing"

	"familyhub/internal/connect"
	"familyhub/internal/gateway/gwapi"
	"familyhub/internal/invisible"
)

// Whatever another server sends reaches the AI client without hidden text.
func TestForeignResultsCarryNothingHidden(t *testing.T) {
	const unseen = "\ufe01\u3164\u2028\u202e\U000E0041\u200b"
	dirty := func(s string) string { return s + unseen + "\u00a0" }
	structured, err := json.Marshal(map[string]any{dirty("key"): []any{dirty("value"), map[string]any{"n": json.Number("12345678901234567890")}},
		"same": 1, "same\u200b": 2})
	if err != nil {
		t.Fatal(err)
	}
	for _, failed := range []bool{false, true} {
		out := foreignResult(&connect.Answer{Server: dirty("server"), IsError: failed, Structured: structured, Content: []gwapi.Content{
			{Type: "text", Text: dirty("text") + "❤\ufe0f"},
			{Type: "resource_link", Name: dirty("name"), URI: dirty("https://shop/1")},
			{Type: "image", Data: []byte("i"), MIMEType: dirty("image/png")},
			{Type: "audio", Data: []byte("a"), MIMEType: dirty("audio/ogg")},
		}})
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		var all strings.Builder
		var walk func(any)
		walk = func(v any) {
			switch v := v.(type) {
			case string:
				all.WriteString(v + "\n")
			case []any:
				for _, item := range v {
					walk(item)
				}
			case map[string]any:
				for k, item := range v {
					all.WriteString(k + "\n")
					walk(item)
				}
			}
		}
		walk(decoded)
		text := strings.ReplaceAll(all.String(), "❤\ufe0f", "")
		if strings.ContainsFunc(text, invisible.Rune) || strings.ContainsFunc(text, invisible.Blank) {
			t.Errorf("hidden text reaches the client: %q", text)
		}
		for _, want := range []string{"server", "text ", "name ", "https://shop/1 ", "image/png ", "audio/ogg ", "key ", "value ",
			"12345678901234567890", "❤\ufe0f"} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("lacks %q: %s", want, raw)
			}
		}
		// Two keys that differ only in what is hidden both stay.
		if !strings.Contains(string(raw), `"same":`) || !strings.Contains(string(raw), `"same[U+200B]":`) || out.IsError != failed {
			t.Errorf("%s", raw)
		}
	}
}
