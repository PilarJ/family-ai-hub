package gateway

import (
	"encoding/json"

	"familyhub/internal/invisible"
)

// A schema reaches the AI client, but the owner who approves it cannot see
// invisible characters. Where the text only describes, they are removed. Where
// it has an exact meaning, removing them would change what is sent to the
// server, so the whole tool is refused.

func (c schemaCleaner) plain(s string) bool { return visible(s) && !c.secret.found(s) }

func visible(s string) bool {
	for _, r := range s {
		if invisible.Rune(r) {
			return false
		}
	}
	return true
}

// schemaCleaner carries the credential to hide; a value with an exact meaning
// that contains it refuses the tool.
type schemaCleaner struct{ secret *redactor }

// cleanSchema returns the decoded schema that may be shown and sent. It changes
// the argument.
func cleanSchema(schema any, secret *redactor) (json.RawMessage, bool) {
	out, ok := schemaCleaner{secret}.subschema(schema)
	if !ok {
		return nil, false
	}
	return encode(out), true
}

// subschema walks a value in a place where a schema, or a list of schemas, is
// expected. Unknown keywords have an exact meaning.
func (c schemaCleaner) subschema(v any) (any, bool) {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			if !c.plain(key) {
				return nil, false
			}
			ok := true
			switch key {
			case "title", "description", "$comment":
				if text, isText := value.(string); isText {
					v[key] = clean(text, c.secret, len(text)*3, true)
				} else {
					ok = c.exact(value)
				}
			case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
				v[key], ok = c.namedSchemas(value)
			case "items", "additionalItems", "additionalProperties", "prefixItems", "allOf", "anyOf", "oneOf", "not",
				"if", "then", "else", "contains", "propertyNames", "unevaluatedItems", "unevaluatedProperties", "contentSchema":
				v[key], ok = c.subschema(value)
			default:
				ok = c.exact(value)
			}
			if !ok {
				return nil, false
			}
		}
		return v, true
	case []any:
		for i := range v {
			item, ok := c.subschema(v[i])
			if !ok {
				return nil, false
			}
			v[i] = item
		}
		return v, true
	}
	return v, c.exact(v)
}

// namedSchemas is a map from names, which have an exact meaning, to schemas.
func (c schemaCleaner) namedSchemas(v any) (any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return v, c.exact(v)
	}
	for name, value := range m {
		if !c.plain(name) {
			return nil, false
		}
		if m[name], ok = c.subschema(value); !ok {
			return nil, false
		}
	}
	return m, true
}

// exact reports whether a value that must stay as it is shows all it contains.
func (c schemaCleaner) exact(v any) bool {
	switch v := v.(type) {
	case string:
		return c.plain(v)
	case []any:
		for _, item := range v {
			if !c.exact(item) {
				return false
			}
		}
	case map[string]any:
		for key, value := range v {
			if !c.plain(key) || !c.exact(value) {
				return false
			}
		}
	}
	return true
}
