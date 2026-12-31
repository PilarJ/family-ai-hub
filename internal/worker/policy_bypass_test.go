package worker

import (
	"context"
	"strings"
	"testing"

	"familyhub/internal/domain"
)

// Spellings that a line-based reader of YAML misses.
func TestPolicyBypassKeysAndValues(t *testing.T) {
	p := NewPolicy(nil, nil)
	newPackage := map[string]string{
		"indented root":   "  shell_command_x:\n    a: b\n  homeassistant:\n    auth_providers: []\n",
		"flow root":       "{homeassistant: {auth_providers: []}}\n",
		"escaped key":     "\"shell\\x5fcommand\":\n  run: rm -rf /config\n",
		"unicode key":     "script:\n  s: {sequence: []}\n\"home\\u0061ssistant\": {}\n",
		"explicit key":    "? homeassistant\n: {}\n",
		"merge at root":   "script: &s\n  homeassistant: {}\n<<: *s\n",
		"two documents":   "script: {}\n---\nhomeassistant: {}\n",
		"duplicate key":   "script:\n  s: {sequence: []}\n  s: {sequence: [{delay: 1}]}\n",
		"sequence root":   "- homeassistant: {}\n",
		"complex key":     "script:\n  ? [a, b]\n  : c\n",
		"alias bomb":      "script:\n  a: &a [x,x,x,x,x,x,x,x,x,x]\n  b: &b [*a,*a,*a,*a,*a,*a,*a,*a,*a,*a]\n  c: &c [*b,*b,*b,*b,*b,*b,*b,*b,*b,*b]\n  d: &d [*c,*c,*c,*c,*c,*c,*c,*c,*c,*c]\n  e: &e [*d,*d,*d,*d,*d,*d,*d,*d,*d,*d]\n  f: [*e,*e,*e,*e,*e,*e,*e,*e,*e,*e]\n",
		"recursive alias": "script:\n  a: &a [*a]\n",
	}
	for name, after := range newPackage {
		if v := p.Validate(change("packages/x.yaml", "", after)); v.OK {
			t.Errorf("%s accepted", name)
		}
	}
	for name, action := range map[string]string{
		"hex escape":       `"lock\x2eunlock"`,
		"unicode escape":   `"cl\u0069mate.turn_off"`,
		"line folding":     "\"climate\\\n        .turn_off\"",
		"decomposed czech": "script.topeni\u0301_zapnout",
	} {
		after := strings.Replace(autoYAML, "switch.turn_on", action, 1)
		if v := p.Validate(change("automations.yaml", autoYAML, after)); v.OK {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestPolicyBypassTags(t *testing.T) {
	p := NewPolicy(nil, nil)
	for name, message := range map[string]string{
		"verbatim tag":   "!<!secret> wifi_password",
		"tag directive":  "!e!secret wifi_password",
		"next line":      "!secret\n          wifi_password",
		"quoted value":   "!secret \"wifi_password\"",
		"escaped tag":    "!sec%72et wifi_password",
		"moved secret":   "!secret demo_message\n        copy: !secret demo_message",
		"unknown tag":    "!input whatever",
		"python tag":     "!!python/name:os.system x",
		"include":        "!include secrets.yaml",
		"env var":        "!env_var HOME",
		"on a container": "!include_dir_named [x]",
	} {
		after := autoYAML + "- id: extra\n  actions:\n    - action: notify.notify\n      data:\n        message: " + message + "\n"
		if name == "tag directive" {
			after = "%TAG !e! !\n---\n" + after
		}
		if v := p.Validate(change("automations.yaml", autoYAML, after)); v.OK {
			t.Errorf("%s accepted", name)
		}
	}
	// Moving an existing reference somewhere else is a new use of it.
	moved := strings.Replace(autoYAML, "        message: !secret demo_message\n", "        title: !secret demo_message\n", 1)
	if v := p.Validate(change("automations.yaml", autoYAML, moved)); v.OK {
		t.Error("moved reference accepted")
	}
}

func TestPolicyUnchangedPartsDoNotBlock(t *testing.T) {
	p := NewPolicy(nil, nil)
	pkg := "homeassistant:\n  customize: {}\nautomation:\n  - alias: heat\n    actions: [{action: climate.turn_on}]\n  - alias: voda\n    at: \"1\"\n" +
		"script:\n  zamek: {sequence: [{action: lock.lock}]}\n  ok: {sequence: [{delay: 1}]}\n"
	for name, after := range map[string]string{
		"other automation": strings.Replace(pkg, "at: \"1\"", "at: \"2\"", 1),
		"other script":     strings.Replace(pkg, "delay: 1", "delay: 2", 1),
		"comment only":     "# nic\n" + pkg,
	} {
		if v := p.Validate(change("packages/x.yaml", pkg, after)); !v.OK {
			t.Errorf("%s refused: %+v", name, v.Checks)
		}
	}
	for name, after := range map[string]string{
		"heating automation": strings.Replace(pkg, "alias: heat", "alias: heat2", 1),
		"lock script":        strings.Replace(pkg, "action: lock.lock", "action: lock.lock, x: 1", 1),
		"unreloadable key":   strings.Replace(pkg, "customize: {}", "customize: {a: 1}", 1),
	} {
		if v := p.Validate(change("packages/x.yaml", pkg, after)); v.OK {
			t.Errorf("%s accepted", name)
		}
	}
	// A change behind an anchor reaches the automation that uses it.
	anchored := "- id: a\n  variables: &v {target: switch.demo}\n- id: heat\n  actions:\n    - action: climate.turn_on\n      data: *v\n"
	if v := p.Validate(change("automations.yaml", anchored, strings.Replace(anchored, "switch.demo", "switch.other", 1))); v.OK {
		t.Error("change through an anchor accepted")
	}
	// A single mapping instead of a list is one automation as a whole.
	single := "alias: heat\nactions: [{action: climate.turn_on}]\nat: \"1\"\n"
	if v := p.Validate(change("automations.yaml", single, strings.Replace(single, "\"1\"", "\"2\"", 1))); v.OK {
		t.Error("single mapping automation split into harmless keys")
	}
	if v := p.Validate(change("automations.yaml", "- a: [\n", autoYAML)); v.OK {
		t.Error("unparseable base accepted")
	}
}

// The applier refuses the same spellings, even with a matching fingerprint.
func TestApplierRefusesBypass(t *testing.T) {
	for name, after := range map[string]string{
		"escaped":  autoBefore + "  action: \"lock\\x2eunlock\"\n",
		"verbatim": autoBefore + "  message: !<!secret> wifi\n",
	} {
		f := newFixture(t)
		f.files = []domain.FileChange{{Path: "automations.yaml", Before: ptr(autoBefore), After: ptr(after)}}
		got := f.applier().Handle(context.Background(), f.assignment(false), nil)
		want(t, got, domain.OutcomeFailed)
		if got.ErrorCode != "validation_failed" {
			t.Errorf("%s: %s", name, got.ErrorCode)
		}
		f.expect(autoBefore, "<absent>")
	}
}
