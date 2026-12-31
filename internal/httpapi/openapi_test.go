package httpapi

import (
	"bytes"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/modules"
	"familyhub/internal/ops"
)

// documentedRoutes reads "METHOD /path" pairs from the paths section. The file
// keeps paths indented by two spaces and methods by four.
func documentedRoutes(t *testing.T) []string {
	raw, err := os.ReadFile("../../api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	var path string
	inPaths := false
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "paths:":
			inPaths = true
		case inPaths && line != "" && line[0] != ' ':
			inPaths = false
		case !inPaths:
		case strings.HasPrefix(line, "  /"):
			path = strings.TrimSuffix(line[2:], ":")
		case strings.HasPrefix(line, "    ") && !strings.HasPrefix(line, "     "):
			method, _, _ := strings.Cut(line[4:], ":")
			switch method {
			case "get", "post", "patch", "put", "delete":
				out = append(out, strings.ToUpper(method)+" "+path)
			}
		}
	}
	return out
}

func TestOpenAPIMatchesRoutes(t *testing.T) {
	s := newServer(Deps{Audience: domain.AudiencePrivate})
	var registered []string
	for _, set := range [][]route{s.userRoutes(), s.nodeRoutes(), s.workRoutes(), s.opsRoutes()} {
		for _, r := range set {
			registered = append(registered, r.pattern)
		}
	}
	registered = append(registered, "POST /mcp", "POST /v1/records/{id}/files", "GET /v1/files/{id}", "GET /v1/files/{id}/preview")
	documented := documentedRoutes(t)

	for _, r := range registered {
		if !slices.Contains(documented, r) {
			t.Errorf("route %s is missing in api/openapi.yaml", r)
		}
	}
	for _, d := range documented {
		// Those are registered by package oauth, not here.
		if strings.Contains(d, " /oauth/") || strings.Contains(d, " /.well-known/") {
			continue
		}
		if !slices.Contains(registered, d) {
			t.Errorf("api/openapi.yaml describes unregistered %s", d)
		}
	}
}

// Regenerate with UPDATE_SCHEMAS=1 go test ./internal/httpapi (as "hubd openapi").
func TestModuleOpenAPIIsCurrent(t *testing.T) {
	if !i18n.English { // the published file is in English; the language is read at the start
		again := exec.Command(os.Args[0], "-test.run=^TestModuleOpenAPIIsCurrent$")
		again.Env = append(os.Environ(), "HUB_LANG=en")
		if out, err := again.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	const file = "../../api/openapi-modules.json"
	want, err := ops.OpenAPI(modules.Catalog, "1")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_SCHEMAS") != "" {
		if err := os.WriteFile(file, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("api/openapi-modules.json is stale (%v)", err)
	}
}
