package panel_test

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

const integration = "../../deploy/ha-integration"

// The dashboards, the automation and the translations shipped for Home
// Assistant parse, and name only entities the integration makes.
func TestShippedIntegrationFiles(t *testing.T) {
	entity := regexp.MustCompile(`\b(?:todo|calendar|sensor|binary_sensor)\.hub_[a-z0-9_]+`)
	source := ""
	seen := 0
	for _, name := range []string{"todo", "calendar", "sensor", "binary_sensor"} {
		raw, err := os.ReadFile(filepath.Join(integration, "custom_components/family_hub", name+".py"))
		if err != nil {
			t.Fatal(err)
		}
		source += string(raw)
	}
	keys := map[string][]string{}
	err := filepath.WalkDir(integration, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		ext := filepath.Ext(path)
		if ext != ".yaml" && ext != ".json" {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		seen++
		var v any
		if ext == ".json" {
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Errorf("%s: %v", path, err)
			}
			if name := filepath.Base(path); name != "manifest.json" {
				keys[name] = leaves("", v)
			}
			return nil
		}
		if err := yaml.Unmarshal(raw, &v); err != nil {
			t.Errorf("%s: %v", path, err)
		}
		for _, id := range entity.FindAllString(string(raw), -1) {
			if _, object, _ := strings.Cut(id, "."); !strings.Contains(source, `"`+object+`"`) {
				t.Errorf("%s: no entity %s", path, id)
			}
		}
		return nil
	})
	if err != nil || seen < 7 {
		t.Fatal(seen, err)
	}
	if !slices.Equal(keys["cs.json"], keys["en.json"]) || !slices.Equal(keys["en.json"], keys["strings.json"]) {
		t.Error("translations differ in their keys")
	}
}

func leaves(prefix string, v any) []string {
	m, ok := v.(map[string]any)
	if !ok {
		return []string{prefix}
	}
	var out []string
	for k, inner := range m {
		out = append(out, leaves(prefix+"."+k, inner)...)
	}
	slices.Sort(out)
	return out
}
