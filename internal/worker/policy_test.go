package worker

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
)

func ptr(s string) *string { return &s }

const autoYAML = `# demo
- id: demo_water_heater
  alias: Ohřev vody
  triggers:
    - trigger: time
      at: "22:00:00"
  actions:
    - action: switch.turn_on
      target:
        entity_id: switch.demo_bojler
- id: demo_alarm_note
  alias: Upozornění
  actions:
    - action: notify.notify
      data:
        message: !secret demo_message
`

func change(path, before, after string) []domain.FileChange {
	f := domain.FileChange{Path: path, After: ptr(after)}
	if before != "" {
		f.Before = ptr(before)
	}
	return []domain.FileChange{f}
}

func TestCheckPath(t *testing.T) {
	p := NewPolicy(nil, nil)
	for _, ok := range []string{"automations.yaml", "scripts.yaml", "scenes.yaml", "packages/voda.yaml"} {
		if err := p.CheckPath(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"secrets.yaml", "packages/secrets.yaml", "packages/Secrets.YAML", "configuration.yaml",
		".storage/auth", "packages/.hidden.yaml", "../automations.yaml", "/etc/passwd", "packages/../secrets.yaml",
		"packages\\x.yaml", "home-assistant_v2.db", "packages/a/b.yaml", "packages/x.sh", ""} {
		if err := p.CheckPath(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	// A wide configured pattern must not open the forbidden files.
	wide := NewPolicy([]string{"*", ".storage/*"}, nil)
	for _, bad := range []string{"secrets.yaml", ".storage/auth", "home-assistant_v2.db"} {
		if err := wide.CheckPath(bad); err == nil {
			t.Errorf("wide pattern accepted %q", bad)
		}
	}
}

func TestCheckYAML(t *testing.T) {
	good := []string{autoYAML, "", "# only comment\n", "[]\n", "{}\n",
		"- id: a\n  variables:\n    x: \"{{ states('a') }}\"\n    y: [1,\n      2]\n  note: >-\n    text: [ unbalanced \" here\n\n    more\n- id: b\n  alias: It's fine\n",
		"sleep:\n  alias: 'It''s'\n  sequence:\n  - delay: 1\n  description: a long\n    continuation line\n"}
	for i, s := range good {
		if err := checkYAML(s); err != nil {
			t.Errorf("good %d: %v", i, err)
		}
	}
	bad := []string{"- id: a\n\talias: b\n", "- id: a\n  alias: \"unclosed\n", "- id: [a\n", "a: 1\njust text\n", "- a: }\n", "a: b\n\x00"}
	for i, s := range bad {
		if err := checkYAML(s); err == nil {
			t.Errorf("bad %d accepted", i)
		}
	}
}

func TestValidateChange(t *testing.T) {
	p := NewPolicy(nil, []string{"sauna"})
	later := strings.Replace(autoYAML, "22:00:00", "23:00:00", 1)
	if v := p.Validate(change("automations.yaml", autoYAML, later)); !v.OK {
		t.Fatalf("harmless change refused: %+v", v.Checks)
	}
	cases := map[string]string{
		"climate":        strings.Replace(autoYAML, "switch.turn_on", "climate.set_temperature", 1),
		"lock":           strings.Replace(autoYAML, "switch.demo_bojler", "lock.front_door", 1),
		"inverter":       strings.Replace(autoYAML, "switch.demo_bojler", "switch.goodwe_export", 1),
		"czech heating":  strings.Replace(autoYAML, "Ohřev vody", "Topení v domě", 1),
		"extra keyword":  strings.Replace(autoYAML, "switch.demo_bojler", "switch.sauna", 1),
		"shell command":  strings.Replace(autoYAML, "switch.turn_on", "shell_command.run", 1),
		"new secret ref": strings.Replace(autoYAML, "switch.demo_bojler", "!secret wifi_password", 1),
		"new include":    autoYAML + "- !include other.yaml\n",
		"broken yaml":    autoYAML + "- alias: \"x\n",
	}
	for name, after := range cases {
		if v := p.Validate(change("automations.yaml", autoYAML, after)); v.OK {
			t.Errorf("%s accepted", name)
		}
	}
	// An untouched protected automation does not block changes elsewhere,
	// but editing one of its lines does.
	mixed := autoYAML + "- id: heat\n  alias: Teplota\n  triggers:\n    - at: \"06:00:00\"\n  actions:\n    - action: climate.turn_on\n"
	if v := p.Validate(change("automations.yaml", mixed, strings.Replace(mixed, "22:00:00", "23:00:00", 1))); !v.OK {
		t.Errorf("unrelated change refused: %+v", v.Checks)
	}
	if v := p.Validate(change("automations.yaml", mixed, strings.Replace(mixed, "06:00:00", "05:00:00", 1))); v.OK {
		t.Error("edit inside a climate automation accepted")
	}
	if v := p.Validate(change("automations.yaml", mixed, autoYAML)); v.OK {
		t.Error("removing a climate automation accepted")
	}
}

func TestValidatePackagesAndShape(t *testing.T) {
	p := NewPolicy(nil, nil)
	ok := "automation voda:\n  - alias: a\ninput_boolean_unused: null\n"
	if v := p.Validate(change("packages/x.yaml", "", "automation voda:\n  - alias: a\nscript:\n  s:\n    sequence: []\n")); !v.OK {
		t.Fatalf("%+v", v.Checks)
	}
	if v := p.Validate(change("packages/x.yaml", "", ok)); v.OK {
		t.Error("package with a non-reloadable key accepted")
	}
	if v := p.Validate(change("packages/x.yaml", "", "homeassistant:\n  auth_providers: []\n")); v.OK {
		t.Error("homeassistant key accepted")
	}
	if v := p.Validate(nil); v.OK {
		t.Error("empty change accepted")
	}
	if v := p.Validate(change("automations.yaml", autoYAML, autoYAML)); v.OK {
		t.Error("no-op accepted")
	}
	if v := p.Validate(append(change("scripts.yaml", "", "a: 1\n"), change("scripts.yaml", "", "a: 2\n")...)); v.OK {
		t.Error("duplicate path accepted")
	}
	if v := p.Validate(change("scripts.yaml", "", "a: "+strings.Repeat("x", domain.MaxProposalBytes)+"\n")); v.OK {
		t.Error("oversize accepted")
	}
}
