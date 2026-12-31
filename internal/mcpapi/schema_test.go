package mcpapi

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"testing"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/modules"
)

const schemaFile = "../../api/mcp-tools.json"

// Regenerate with UPDATE_SCHEMAS=1 go test ./internal/mcpapi (same output as
// "hubd mcp-schema").
func TestSchemaFileIsCurrent(t *testing.T) {
	if !i18n.English { // the published file is in English; the language is read at the start
		again := exec.Command(os.Args[0], "-test.run=^TestSchemaFileIsCurrent$")
		again.Env = append(os.Environ(), "HUB_LANG=en")
		if out, err := again.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	want, err := Schemas(modules.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("UPDATE_SCHEMAS") != "" {
		if err := os.WriteFile(schemaFile, want, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("api/mcp-tools.json is stale")
	}
}

func TestEveryToolIsDescribed(t *testing.T) {
	var names []string
	for _, d := range toolDefs {
		names = append(names, d.name)
		props := d.input["properties"].(map[string]any)
		for name, p := range props {
			if p.(map[string]any)["description"] == nil {
				t.Errorf("%s.%s has no description", d.name, name)
			}
			if name == "user_id" {
				t.Errorf("%s accepts user_id", d.name)
			}
		}
		if d.input["additionalProperties"] != false {
			t.Errorf("%s allows unknown arguments", d.name)
		}
		if d.title == "" || d.description == "" || d.run == nil {
			t.Errorf("%s is incomplete", d.name)
		}
		if _, err := json.Marshal(d.tool()); err != nil {
			t.Errorf("%s: %v", d.name, err)
		}
	}
	all := append(append([]string{}, familyTools...), domain.ToolWorkInvoices)
	if len(names) != len(all) {
		t.Errorf("definitions %v do not match tool lists %v", names, all)
	}
}

// Every client filter must know the state of a change that was not deployed.
func TestManualDeployStateIsKnown(t *testing.T) {
	if !ValidTaskState(string(domain.StateManualDeploy)) {
		t.Fatal("task_list cannot filter manual_deploy_required")
	}
}

// Clients choose a tool by its description, so every parameter has one too.
func TestEveryModuleToolIsDescribed(t *testing.T) {
	for _, o := range modules.Catalog.All() {
		if o.Title == "" || len(o.Description) < 40 || len(o.Profiles) == 0 {
			t.Errorf("%s is incomplete", o.Name)
		}
		for name, p := range o.Input["properties"].(map[string]any) {
			if p.(map[string]any)["description"] == nil {
				t.Errorf("%s.%s has no description", o.Name, name)
			}
			if name == "user_id" {
				t.Errorf("%s accepts user_id", o.Name)
			}
		}
	}
}
