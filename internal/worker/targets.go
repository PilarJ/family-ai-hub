package worker

// Automatic deployment is an allowlist: a change may be deployed only if every
// entity its automations and scripts act on was named by the owner, and only
// for the kinds of configuration whose loading can be confirmed afterwards.

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// DemoAutoEntities are the fictional devices of config/demo.
var DemoAutoEntities = []string{"switch.demo_bojler", "light.demo_chodba", "light.demo_obyvak"}

// WithAutoApply sets the exact entities that may be changed automatically. With
// none, nothing is deployed automatically.
func (p Policy) WithAutoApply(entities []string) Policy {
	p.auto = map[string]bool{}
	for _, e := range entities {
		if entityID.MatchString(e) {
			p.auto[e] = true
		}
	}
	return p
}

// configRef names one automation (by id) or script (by key).
type configRef struct{ kind, id string }

func (r configRef) String() string {
	if r.kind == "automation" {
		return i18n.T("automatizace ") + truncate(r.id, 60)
	}
	return i18n.T("skript ") + truncate(r.id, 60)
}

// configChange is what Home Assistant has to hold before and after; nil = none.
type configChange struct{ before, after map[string]any }

// changedConfigs returns the changed automations and scripts, and the reasons
// why parts of the change cannot be deployed or confirmed automatically.
func changedConfigs(files []domain.FileChange) (map[configRef]configChange, []string) {
	out, manual := map[configRef]configChange{}, []string(nil)
	for _, f := range files {
		before, err1 := analyse(f.Path, deref(f.Before))
		after, err2 := analyse(f.Path, deref(f.After))
		if errors.Join(err1, err2) != nil {
			manual = append(manual, f.Path+i18n.T(": obsah nelze rozebrat"))
			continue
		}
		for side, units := range [][]unit{onlyIn(before, after), onlyIn(after, before)} {
			for _, u := range units {
				ref, cfg, err := identify(f.Path, u)
				if err != nil {
					manual = append(manual, f.Path+": "+err.Error())
					continue
				}
				c := out[ref]
				slot := &c.before
				if side == 1 {
					slot = &c.after
				}
				if *slot != nil {
					manual = append(manual, f.Path+": "+ref.String()+i18n.T(" je v návrhu dvakrát"))
				}
				*slot = cfg
				out[ref] = c
			}
		}
	}
	slices.Sort(manual)
	return out, slices.Compact(manual)
}

// onlyIn returns the units of a that b does not hold.
func onlyIn(a, b document) []unit {
	count := map[string]int{}
	for _, u := range b.units {
		count[u.canon]++
	}
	var out []unit
	for _, u := range a.units {
		if count[u.canon]--; count[u.canon] < 0 {
			out = append(out, u)
		}
	}
	return out
}

// identify recognises the two kinds whose loaded configuration Home Assistant
// can report back.
func identify(file string, u unit) (configRef, map[string]any, error) {
	var ref configRef
	domainName, _, _ := strings.Cut(u.key, " ")
	switch isPackage := strings.HasPrefix(file, "packages/"); {
	case file == "automations.yaml" && u.key == "", isPackage && domainName == "automation":
		ref.kind = "automation"
	case u.script != "":
		ref = configRef{"script", u.script}
	default:
		return ref, nil, errors.New(i18n.T("tento druh konfigurace (scéna, šablona apod.) nelze po nasazení ověřit"))
	}
	if u.tagged || u.body == nil {
		return ref, nil, errors.New(i18n.T("změněná část obsahuje !secret nebo !include a nelze ji ověřit"))
	}
	cfg, err := plainConfig(u.body)
	if err != nil {
		return ref, nil, errors.New(i18n.T("změněnou část nelze přečíst"))
	}
	if ref.kind == "automation" {
		if id := cfg["id"]; id != nil {
			ref.id = fmt.Sprint(id)
		}
		if ref.id == "" {
			return ref, nil, errors.New(i18n.T("automatizace bez id nelze po nasazení ověřit"))
		}
	}
	return ref, cfg, nil
}

// Home Assistant reads YAML 1.1: these plain words are booleans and 22:00:00
// without quotes is a number.
var (
	yaml11Bool = map[string]string{"yes": "true", "Yes": "true", "YES": "true", "on": "true", "On": "true", "ON": "true",
		"no": "false", "No": "false", "NO": "false", "off": "false", "Off": "false", "OFF": "false"}
	sexagesimal = regexp.MustCompile(`^[1-9][0-9]*(:[0-5]?[0-9])+$`)
)

func yaml11(n *yaml.Node, depth int) *yaml.Node {
	if depth > maxYAMLDepth {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
	}
	if n.Kind == yaml.AliasNode {
		return yaml11(n.Alias, depth+1)
	}
	c := *n
	c.Anchor = ""
	if c.Kind == yaml.ScalarNode && c.Style == 0 {
		if v, ok := yaml11Bool[c.Value]; ok && c.ShortTag() == "!!str" {
			c.Tag, c.Value = "!!bool", v
		} else if c.ShortTag() == "!!str" && sexagesimal.MatchString(c.Value) {
			total := 0
			for _, part := range strings.Split(c.Value, ":") {
				v, _ := strconv.Atoi(part)
				total = total*60 + v
			}
			c.Tag, c.Value = "!!int", strconv.Itoa(total)
		}
	}
	c.Content = make([]*yaml.Node, len(n.Content))
	for i, child := range n.Content {
		c.Content[i] = yaml11(child, depth+1)
	}
	return &c
}

// plainConfig decodes a mapping the way it arrives back from Home Assistant.
func plainConfig(n *yaml.Node) (map[string]any, error) {
	var v any
	if err := yaml11(n, 0).Decode(&v); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return nil, errors.New("not a mapping")
	}
	return normalizeConfig(out), nil
}

// normalizeConfig removes the difference between old and new key names, which
// Home Assistant renames while it loads.
func normalizeConfig(cfg map[string]any) map[string]any {
	out := maps.Clone(cfg)
	for old, name := range map[string]string{"trigger": "triggers", "condition": "conditions", "action": "actions"} {
		if v, ok := out[old]; ok && out[name] == nil {
			delete(out, old)
			out[name] = v
		}
	}
	var walk func(v any, inTriggers bool) any
	walk = func(v any, inTriggers bool) any {
		switch x := v.(type) {
		case []any:
			list := make([]any, len(x))
			for i, e := range x {
				list[i] = walk(e, inTriggers)
			}
			return list
		case map[string]any:
			m := map[string]any{}
			for k, e := range x {
				if k == "service" && x["action"] == nil {
					k = "action"
				}
				if k == "platform" && inTriggers && x["trigger"] == nil {
					k = "trigger"
				}
				m[k] = walk(e, inTriggers)
			}
			return m
		}
		return v
	}
	for k, v := range out {
		out[k] = walk(v, k == "triggers")
	}
	return out
}

// AutoCheck says whether the change may be deployed without a person doing it.
// It adds to Validate, which applies to listed entities too.
func (p Policy) AutoCheck(files []domain.FileChange) domain.Check {
	check := domain.Check{Name: i18n.T("automatické nasazení")}
	if len(p.auto) == 0 {
		check.Detail = i18n.T("seznam entit pro automatické nasazení (auto_apply_entities) je prázdný")
		return check
	}
	changes, reasons := changedConfigs(files)
	for ref, c := range changes {
		for _, cfg := range []map[string]any{c.before, c.after} {
			if cfg == nil {
				continue
			}
			if err := p.checkConfig(ref.kind, cfg); err != nil {
				reasons = append(reasons, ref.String()+": "+err.Error())
			}
		}
	}
	slices.Sort(reasons)
	check.Detail = truncate(strings.Join(slices.Compact(reasons), "; "), 800)
	check.OK = check.Detail == ""
	return check
}

func (p Policy) checkConfig(kind string, cfg map[string]any) error {
	if cfg["use_blueprint"] != nil {
		return errors.New(i18n.T("akce jsou skryté v blueprintu"))
	}
	key := "sequence"
	if kind == "automation" {
		key = "actions"
	}
	if cfg[key] == nil {
		return errors.New(i18n.T("chybí seznam akcí, cíle nelze určit"))
	}
	return p.checkSteps(cfg[key], 0)
}

func (p Policy) listed(entity string) error {
	if !p.auto[entity] {
		return fmt.Errorf(i18n.T("cíl %q není na seznamu pro automatické nasazení"), truncate(entity, 80))
	}
	return nil
}

// stepKeys are the keys understood in an action step. Anything else could act on
// something and is left to a person.
var stepKeys = []string{"alias", "enabled", "continue_on_error", "metadata", "response_variable",
	"action", "target", "data", "data_template", "entity_id", "scene",
	"delay", "wait_template", "wait_for_trigger", "timeout", "continue_on_timeout",
	"condition", "conditions", "value_template", "state", "attribute", "for", "after", "before", "weekday",
	"above", "below", "zone", "id", "match", "after_offset", "before_offset", "and", "or", "not",
	"variables", "stop", "error", "set_conversation_response",
	"choose", "default", "if", "then", "else", "repeat", "parallel", "sequence"}

func (p Policy) checkSteps(v any, depth int) error {
	switch x := v.(type) {
	case nil:
		return nil
	case []any:
		for _, step := range x {
			if err := p.checkSteps(step, depth); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if depth > 20 {
			return errors.New(i18n.T("akce jsou příliš vnořené"))
		}
		return p.checkStep(x, depth+1)
	}
	return errors.New(i18n.T("akci nelze rozebrat"))
}

func (p Policy) checkStep(m map[string]any, depth int) error {
	for key := range m {
		if !slices.Contains(stepKeys, key) {
			return fmt.Errorf(i18n.T("neznámý druh akce (%q)"), truncate(key, 40))
		}
	}
	has := func(keys ...string) bool {
		return slices.ContainsFunc(keys, func(k string) bool { _, ok := m[k]; return ok })
	}
	control := has("choose", "if", "repeat", "parallel", "sequence")
	if has("action", "scene") && (control || has("action") && has("scene")) {
		return errors.New(i18n.T("nejednoznačná akce"))
	}
	switch {
	case has("action"):
		return p.checkCall(m)
	case has("scene"):
		scene, _ := m["scene"].(string)
		return p.listed(scene)
	case has("target", "data", "data_template"):
		return errors.New(i18n.T("neznámý druh akce"))
	}
	if !control && !has("delay", "wait_template", "wait_for_trigger", "condition", "and", "or", "not",
		"variables", "stop", "set_conversation_response") {
		return errors.New(i18n.T("neznámý druh akce"))
	}
	nested := []any{m["default"], m["then"], m["else"], m["parallel"], m["sequence"]}
	if choose := m["choose"]; choose != nil {
		options, ok := choose.([]any)
		if !ok {
			options = []any{choose}
		}
		for _, o := range options {
			option, ok := o.(map[string]any)
			if !ok {
				return errors.New(i18n.T("akci nelze rozebrat"))
			}
			nested = append(nested, option["sequence"])
		}
	}
	if repeat := m["repeat"]; repeat != nil {
		r, ok := repeat.(map[string]any)
		if !ok {
			return errors.New(i18n.T("akci nelze rozebrat"))
		}
		nested = append(nested, r["sequence"])
	}
	for _, n := range nested {
		if err := p.checkSteps(n, depth); err != nil {
			return err
		}
	}
	return nil
}

// plainArguments are the only arguments besides entity_id that a deployed action
// may carry. They set how the listed entity behaves. Any other argument could
// name something else to act on, in a form only its integration understands. A
// script called by its name takes none: its author decides what they mean.
var plainArguments = append([]string{
	"color_name", "white", "rgbw_color", "rgbww_color", "effect", "flash", "profile",
	"temperature", "target_temp_high", "target_temp_low", "humidity", "hvac_mode", "preset_mode", "fan_mode",
	"percentage", "value", "option", "date", "time", "datetime", "timestamp",
}, harmlessValues...)

// checkCall requires explicit, listed targets. A listed entity only bounds a
// service of its own domain: mqtt.publish or notify with an entity_id in data
// would reach far beyond it.
func (p Policy) checkCall(m map[string]any) error {
	service, _ := m["action"].(string)
	domainName, name, ok := strings.Cut(service, ".")
	if !ok || !entityID.MatchString(service) {
		return errors.New(i18n.T("název akce nelze ověřit"))
	}
	var entities []string
	hasArguments := false
	collect := func(v any) error {
		list, isList := v.([]any)
		if !isList {
			list = []any{v}
		}
		for _, e := range list {
			s, ok := e.(string)
			if !ok {
				return errors.New(i18n.T("entity_id nelze přečíst"))
			}
			for _, part := range strings.Split(s, ",") {
				entities = append(entities, strings.TrimSpace(part))
			}
		}
		return nil
	}
	if v, ok := m["entity_id"]; ok {
		if err := collect(v); err != nil {
			return err
		}
	}
	for _, key := range []string{"target", "data", "data_template"} {
		v, ok := m[key]
		if !ok || v == nil {
			continue
		}
		values, isMap := v.(map[string]any)
		if !isMap {
			return fmt.Errorf(i18n.T("%s nelze přečíst"), key)
		}
		hasArguments = hasArguments || len(values) > 0
		for k, value := range values {
			switch {
			case k == "entity_id":
				if err := collect(value); err != nil {
					return err
				}
			case key == "target" || !slices.Contains(plainArguments, k):
				return fmt.Errorf(i18n.T("volbu %q nelze ověřit"), truncate(k, 40))
			}
		}
	}
	// A script called by its own name is itself the target.
	if domainName == "script" && !slices.Contains([]string{"turn_on", "turn_off", "toggle"}, name) {
		if len(entities) > 0 || hasArguments {
			return errors.New(i18n.T("volání skriptu s parametry nelze ověřit, jejich význam určuje skript"))
		}
		return p.listed(service)
	}
	if len(entities) == 0 {
		return fmt.Errorf(i18n.T("akce %q neuvádí cílové entity"), truncate(service, 60))
	}
	generic := domainName == "homeassistant" && slices.Contains([]string{"turn_on", "turn_off", "toggle"}, name)
	for _, e := range entities {
		if err := p.listed(e); err != nil {
			return err
		}
		if own, _, _ := strings.Cut(e, "."); own != domainName && !generic {
			return fmt.Errorf(i18n.T("akce %q nepatří k entitě %q"), truncate(service, 60), truncate(e, 80))
		}
	}
	return nil
}
