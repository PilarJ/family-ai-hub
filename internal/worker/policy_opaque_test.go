package worker

import (
	"strings"
	"testing"

	"familyhub/internal/domain"
)

func TestPolicyOpaqueTargets(t *testing.T) {
	p := NewPolicy(nil, nil)
	auto := func(action string) string {
		return "- id: a\n  alias: Test\n  actions:\n" + action
	}
	before := auto("    - action: light.turn_on\n      target:\n        entity_id: light.hall\n")
	refused := map[string]string{
		"device_id":        "    - device_id: 0123abc\n      domain: switch\n      type: turn_on\n",
		"area_id":          "    - action: light.turn_off\n      target:\n        area_id: kitchen\n",
		"floor_id":         "    - action: light.turn_off\n      data:\n        floor_id: ground\n",
		"label_id":         "    - action: light.turn_off\n      target: {label_id: x}\n",
		"service template": "    - service: \"switch.turn_{{ 'on' }}\"\n",
		"action template":  "    - action: \"{% if x %}a.b{% endif %}\"\n",
		"service_template": "    - service_template: \"{{ s }}\"\n",
		"entity template":  "    - action: switch.turn_on\n      target:\n        entity_id: \"{{ e }}\"\n",
		"entity list":      "    - action: switch.turn_on\n      data:\n        entity_id:\n          - light.a\n          - \"{{ e }}\"\n",
		"target template":  "    - action: switch.turn_on\n      target: \"{{ t }}\"\n",
		"data template":    "    - action: switch.turn_on\n      data: \"{{ d }}\"\n",
		"templated key":    "    - action: switch.turn_on\n      data:\n        \"{{ k }}\": light.a\n",
		"alias":            "    - alias: &t \"{{ e }}\"\n      action: switch.turn_on\n      target:\n        entity_id: *t\n",
		"merge":            "    - variables: &m {area_id: x}\n      action: switch.turn_on\n      target:\n        <<: *m\n",
		"everything":       "    - action: homeassistant.turn_off\n      target:\n        entity_id: all\n",
		"registry id":      "    - action: switch.turn_on\n      target:\n        entity_id: 0123456789abcdef0123456789abcdef\n",
		"everything, case": "    - action: homeassistant.turn_off\n      target:\n        entity_id: \" All \"\n",
		"comma list":       "    - action: switch.turn_on\n      target:\n        entity_id: light.a, 0123456789ABCDEF0123456789abcdef\n",
		"not an entity":    "    - action: switch.turn_on\n      target:\n        entity_id: kitchen\n",
		"scene entities":   "    - action: scene.apply\n      data:\n        entities: \"{{ {'x.y': 'on'} }}\"\n",
		"scene snapshot":   "    - action: scene.create\n      data:\n        scene_id: a\n        snapshot_entities: \"{{ e }}\"\n",
		"group add":        "    - action: group.set\n      data:\n        object_id: a\n        add_entities:\n          - \"{{ e }}\"\n",
		"group members":    "    - action: media_player.join\n      data:\n        group_members: \"{{ e }}\"\n",
		"group object":     "    - action: group.set\n      data:\n        object_id: \"{{ g }}\"\n        state: \"on\"\n",
		"script variables": "    - action: script.turn_on\n      target:\n        entity_id: script.a\n      data:\n        variables:\n          x: \"{{ e }}\"\n",
		"unknown data key": "    - action: mqtt.publish\n      data:\n        topic: \"{{ t }}\"\n",
		"nested data":      "    - action: notify.mobile\n      data:\n        message: x\n        data:\n          url: \"{{ u }}\"\n",
		"merged data":      "    - variables: &m {topic: \"{{ t }}\"}\n      action: mqtt.publish\n      data:\n        <<: *m\n",
		"blueprint":        "    - use_blueprint:\n        path: x.yaml\n",
	}
	for name, action := range refused {
		v := p.Validate(change("automations.yaml", before, auto(action)))
		if v.OK || !strings.Contains(problems(v), "cíl nelze ověřit") {
			t.Errorf("%s: %s", name, problems(v))
		}
	}
	allowed := "    - action: light.turn_on\n      target:\n        entity_id: light.hall, Light.Kitchen\n      data:\n        brightness: \"{{ 10 * 2 }}\"\n" +
		"    - action: notify.mobile\n      data:\n        message: \"{% if true %}Ahoj{% endif %}\"\n" +
		"  conditions:\n    - condition: template\n      value_template: \"{{ is_state('sun.sun', 'below_horizon') }}\"\n"
	if v := p.Validate(change("automations.yaml", before, auto(allowed))); !v.OK {
		t.Error(problems(v))
	}
	// The denylist still applies to templates in values.
	bad := "    - action: notify.mobile\n      data:\n        message: \"{{ states('climate.living') }}\"\n"
	if v := p.Validate(change("automations.yaml", before, auto(bad))); v.OK {
		t.Error("denylist skipped a template value")
	}
	// An untouched opaque automation does not block other edits.
	old := "- id: old\n  actions:\n    - device_id: abc\n      type: turn_on\n"
	if v := p.Validate(change("automations.yaml", old+before, old+auto(allowed))); !v.OK {
		t.Error(problems(v))
	}
	pkg := "script:\n  a:\n    sequence:\n      - action: light.turn_off\n        target:\n          area_id: x\n"
	if v := p.Validate(change("packages/p.yaml", "", pkg)); v.OK {
		t.Error("package script accepted")
	}
}

func TestApplierRefusesOpaqueTarget(t *testing.T) {
	f := newFixture(t)
	after := autoBefore + "- id: x\n  actions:\n    - action: light.turn_off\n      target:\n        area_id: hall\n"
	f.files = []domain.FileChange{{Path: "automations.yaml", Before: ptr(autoBefore), After: ptr(after)}}
	res := f.run(f.applier(), false)
	want(t, res, domain.OutcomeFailed)
	if f.read("automations.yaml") != autoBefore {
		t.Fatal("file written")
	}
}
