package ops

import (
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"familyhub/internal/i18n"
)

// OpenAPI describes the REST form of the operations (api/openapi-modules.json).
func OpenAPI(c *Catalog, version string) ([]byte, error) {
	paths := map[string]any{}
	for _, o := range c.All() {
		op := map[string]any{"operationId": o.Name, "summary": o.Title, "description": o.Description,
			"tags": []string{o.Module}, "security": []any{map[string]any{"bearer": []string{}}},
			"responses": map[string]any{
				map[bool]string{true: "201", false: "200"}[o.Kind == Create]: map[string]any{"description": i18n.T("Výsledek jako JSON.")},
				"default": map[string]any{"description": i18n.T("Chyba podle api/errors.md.")}}}
		if o.Module == "" {
			op["tags"] = []string{"core"}
		}
		props := o.Input["properties"].(map[string]any)
		required := map[string]bool{}
		if list, ok := o.Input["required"].([]string); ok {
			for _, name := range list {
				required[name] = true
			}
		}
		var params []any
		body, need := map[string]any{}, []string{}
		for name, p := range props {
			in := ""
			if strings.Contains(o.Path(), "{"+name+"}") {
				in = "path"
			} else if o.Method() == "GET" || o.Method() == "DELETE" {
				in = "query"
			}
			if in == "" {
				body[name] = p
				if required[name] {
					need = append(need, name)
				}
				continue
			}
			param := map[string]any{"name": name, "in": in, "required": in == "path" || required[name], "schema": p}
			if p.(map[string]any)["type"] == "array" {
				param["style"], param["explode"] = "form", false
			}
			params = append(params, param)
		}
		sortBy(params, func(v any) string { return v.(map[string]any)["name"].(string) })
		sortBy(need, func(s string) string { return s })
		if params != nil {
			op["parameters"] = params
		}
		if len(body) > 0 {
			schema := map[string]any{"type": "object", "additionalProperties": false, "properties": body}
			if len(need) > 0 {
				schema["required"] = need
			}
			op["requestBody"] = map[string]any{"required": len(need) > 0,
				"content": map[string]any{"application/json": map[string]any{"schema": schema}}}
		}
		path, _ := paths[o.Path()].(map[string]any)
		if path == nil {
			path = map[string]any{}
			paths[o.Path()] = path
		}
		path[strings.ToLower(o.Method())] = op
	}
	out, err := json.MarshalIndent(map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{"title": i18n.T("Family AI Hub: rodinné moduly"), "version": version,
			"description": i18n.T("Vygenerováno z definic operací (hubd openapi). Ostatní cesty popisuje openapi.yaml.")},
		"paths":      paths,
		"components": map[string]any{"securitySchemes": map[string]any{"bearer": map[string]any{"type": "http", "scheme": "bearer"}}},
	}, "", "  ")
	return append(out, '\n'), err
}

func sortBy[T any](list []T, key func(T) string) {
	slices.SortFunc(list, func(a, b T) int { return cmp.Compare(key(a), key(b)) })
}
