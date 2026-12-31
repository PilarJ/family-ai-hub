package worker

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"familyhub/internal/i18n"
)

// Limits of one document after aliases are expanded.
const (
	maxYAMLNodes = 200_000
	maxYAMLDepth = 100
	maxYAMLCanon = 8 << 20
)

// parseYAML returns the root of a single document, nil for an empty one. Home
// Assistant loads one document only, so more of them are ambiguous.
func parseYAML(s string) (*yaml.Node, error) {
	dec := yaml.NewDecoder(strings.NewReader(s))
	var doc, next yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return nil, nil
	} else if err != nil {
		return nil, errors.New(i18n.T("neplatný YAML"))
	}
	if err := dec.Decode(&next); !errors.Is(err, io.EOF) {
		return nil, errors.New(i18n.T("soubor obsahuje víc YAML dokumentů nebo neplatný text za dokumentem"))
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 {
		return nil, errors.New(i18n.T("neplatný YAML"))
	}
	return doc.Content[0], nil
}

// checkYAML is the shape check: the text parses into one unambiguous document.
// Home Assistant's check_config remains the authoritative check.
func checkYAML(s string) error {
	if bytes.ContainsRune([]byte(s), 0) {
		return errors.New(i18n.T("soubor obsahuje binární data"))
	}
	root, err := parseYAML(s)
	if err != nil {
		return err
	}
	w := newWalker()
	if root != nil {
		w.node(root, "", 0)
	}
	if w.err == nil && w.duplicate != "" {
		return errors.New(i18n.T("duplicitní klíč"))
	}
	return w.err
}

// tagged is one use of a custom tag such as !secret, together with the mapping
// keys leading to it. List positions are left out so that reordering is free.
type tagged struct{ where, tag, value string }

// unit is what a person thinks of as one thing: an automation, a scene, a
// script. canon is its decoded content with aliases expanded.
type unit struct {
	key       string   // the root key it lives under, "" for a root list
	canon     string   // identity used to decide whether it changed
	text      []string // every decoded key and scalar
	ambiguous string   // reason why the unit cannot be judged
	opaque    []string // targets that cannot be read from the file
	body      *yaml.Node
	script    string // script id, empty for everything else
	tagged    bool   // holds !secret, !include or another custom tag
}

type walker struct {
	nodes     int
	canon     strings.Builder
	text      []string
	tags      []tagged
	duplicate string
	complex   bool
	templates int // scalars holding a Jinja template
	vague     int // entity references that do not name an entity
	opaque    []string
	err       error
}

func newWalker() *walker { return &walker{} }

var standardTags = []string{"", "!!str", "!!int", "!!float", "!!bool", "!!null", "!!seq", "!!map", "!!timestamp", "!!merge"}

// node walks n with aliases expanded and returns its canonical form.
func (w *walker) node(n *yaml.Node, where string, depth int) {
	if w.err != nil {
		return
	}
	if w.nodes++; w.nodes > maxYAMLNodes || depth > maxYAMLDepth || w.canon.Len() > maxYAMLCanon {
		w.err = errors.New(i18n.T("YAML je po rozbalení aliasů příliš velký nebo hluboký"))
		return
	}
	if n.Kind == yaml.AliasNode {
		if n.Alias == nil {
			w.err = errors.New(i18n.T("neplatný alias"))
			return
		}
		w.node(n.Alias, where, depth+1)
		return
	}
	tag := n.ShortTag()
	if !slices.Contains(standardTags, tag) {
		value := n.Value
		if n.Kind != yaml.ScalarNode {
			value = fmt.Sprintf(i18n.T("<%d položek>"), len(n.Content))
		}
		w.tags = append(w.tags, tagged{where, tag, value})
	}
	w.canon.WriteString(strconv.Quote(tag))
	switch n.Kind {
	case yaml.ScalarNode:
		w.canon.WriteString(strconv.Quote(n.Value))
		w.text = append(w.text, n.Value)
		if isTemplate(n.Value) {
			w.templates++
		}
		if !namesEntities(n.Value) {
			w.vague++
		}
	case yaml.SequenceNode:
		w.canon.WriteByte('[')
		for _, c := range n.Content {
			w.node(c, where, depth+1)
			w.canon.WriteByte(',')
		}
		w.canon.WriteByte(']')
	case yaml.MappingNode:
		w.canon.WriteByte('{')
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := resolve(n.Content[i])
			name := ""
			if k == nil || k.Kind != yaml.ScalarNode {
				w.complex = true
			} else {
				name = k.Value
				if seen[name] && name != "<<" {
					w.duplicate = name
				}
				seen[name] = true
			}
			w.node(n.Content[i], where, depth+1)
			w.canon.WriteByte(':')
			templates, vague := w.templates, w.vague
			w.node(n.Content[i+1], where+"/"+name, depth+1)
			w.canon.WriteByte(',')
			w.checkTarget(name, resolve(n.Content[i+1]), w.templates > templates, w.vague > vague)
		}
		w.canon.WriteByte('}')
	default:
		w.err = errors.New(i18n.T("neplatný YAML"))
	}
}

var entityID = regexp.MustCompile(`^[a-z0-9_]+\.[a-z0-9_]+$`)

// targetKey covers every argument that names what an action acts on, such as
// entity_id, snapshot_entities, add_entities, group_members or scene_id.
var targetKey = regexp.MustCompile(`(?i)(^|_)(target|entity|entities|entity_ids?|members|group|scene|script)(_id)?$`)

// harmlessValues are the only arguments of an action that may be computed by a
// template: they say how much or what text, never which device. Everything else
// is refused, because integrations name targets in too many ways to list.
var harmlessValues = []string{
	"message", "title", "brightness", "brightness_pct", "brightness_step", "brightness_step_pct",
	"color_temp", "color_temp_kelvin", "kelvin", "rgb_color", "hs_color", "xy_color",
	"transition", "volume_level", "position", "tilt_position", "duration",
}

// harmlessTemplates reports whether every template below an action's data
// belongs to a harmless value. The caller has already bounded the tree.
func harmlessTemplates(value *yaml.Node) bool {
	if value == nil || value.Kind != yaml.MappingNode {
		return false
	}
	for i := 0; i+1 < len(value.Content); i += 2 {
		key := resolve(value.Content[i])
		if hasTemplate(key) || (hasTemplate(value.Content[i+1]) && !slices.Contains(harmlessValues, key.Value)) {
			return false
		}
	}
	return true
}

func hasTemplate(n *yaml.Node) bool {
	n = resolve(n)
	return n != nil && (isTemplate(n.Value) || slices.ContainsFunc(n.Content, hasTemplate))
}

// namesEntities reads the value like Home Assistant does: case-insensitive and
// comma separated. "all", "none" and internal registry IDs name no entity.
func namesEntities(value string) bool {
	for _, part := range strings.Split(value, ",") {
		if !entityID.MatchString(strings.ToLower(strings.TrimSpace(part))) {
			return false
		}
	}
	return true
}

// isTemplate mirrors Home Assistant's test for a Jinja template.
func isTemplate(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, "{%") || strings.Contains(s, "{#")
}

// checkTarget records what makes the affected entities unknowable from the
// text, so that the denylist could not judge them. templated and vague describe
// the whole value of key. Templates elsewhere (brightness, message, conditions)
// are fine.
func (w *walker) checkTarget(key string, value *yaml.Node, templated, vague bool) {
	scalar := value != nil && value.Kind == yaml.ScalarNode
	var reason string
	switch {
	case isTemplate(key):
		reason = i18n.T("šablona v názvu klíče")
	case key == "device_id" || key == "area_id" || key == "floor_id" || key == "label_id":
		reason = i18n.T("cíl je určen přes ") + key
	case key == "use_blueprint":
		reason = i18n.T("akce jsou skryté v blueprintu")
	case (key == "service" || key == "action" || key == "service_template") && scalar && templated:
		reason = i18n.T("název akce skládá šablona")
	case (key == "data" || key == "data_template" || key == "service_data") && templated && w.err == nil && !harmlessTemplates(value):
		reason = i18n.T("data akce skládá šablona")
	case targetKey.MatchString(key) && templated:
		reason = i18n.T("cíl skládá šablona")
	case key == "entity_id" && vague:
		reason = i18n.T("cíl je „all“ nebo interní identifikátor entity")
	default:
		return
	}
	if !slices.Contains(w.opaque, reason) {
		w.opaque = append(w.opaque, reason)
	}
}

func resolve(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode && i < maxYAMLDepth; i++ {
		n = n.Alias
	}
	return n
}

type document struct {
	units []unit
	tags  []tagged
}

// analyse splits a configuration file into units. name decides how: scripts and
// packages are keyed by name, everything else is a list of items or one whole.
func analyse(name, content string) (document, error) {
	var d document
	if strings.ContainsRune(content, 0) {
		return d, errors.New(i18n.T("soubor obsahuje binární data"))
	}
	root, err := parseYAML(content)
	if err != nil || root == nil {
		return d, err
	}
	// One walk over everything first: it bounds the size and collects the tags.
	all := newWalker()
	all.node(root, "", 0)
	if all.err != nil {
		return d, all.err
	}
	d.tags = all.tags
	root = resolve(root)

	total := 0
	add := func(key, label string, nodes ...*yaml.Node) error {
		w := newWalker()
		w.nodes = total
		w.canon.WriteString(strconv.Quote(label))
		for _, n := range nodes {
			w.node(n, "", 0)
		}
		if total = w.nodes; w.err != nil {
			return w.err
		}
		u := unit{key: key, canon: w.canon.String(), text: w.text, opaque: w.opaque, tagged: len(w.tags) > 0}
		if len(nodes) > 0 {
			u.body = resolve(nodes[len(nodes)-1])
		}
		if w.duplicate != "" {
			u.ambiguous = i18n.T("duplicitní klíč")
		} else if w.complex {
			u.ambiguous = i18n.T("klíč není prostý text")
		}
		d.units = append(d.units, u)
		return nil
	}
	items := func(key string, n *yaml.Node) error {
		for _, c := range n.Content {
			if err := add(key, key, c); err != nil {
				return err
			}
		}
		return nil
	}

	isPackage := strings.HasPrefix(name, "packages/")
	switch {
	case root.Kind == yaml.SequenceNode && !isPackage:
		return d, items("", root)
	case root.Kind == yaml.MappingNode && (isPackage || name == "scripts.yaml"):
		seen := map[string]int{}
		for i := 0; i+1 < len(root.Content); i += 2 {
			k, v := root.Content[i], resolve(root.Content[i+1])
			if r := resolve(k); r == nil || r.Kind != yaml.ScalarNode {
				return d, errors.New(i18n.T("klíč není prostý text"))
			}
			key := resolve(k).Value
			if seen[key]++; seen[key] > 1 {
				d.units = append(d.units, unit{key: key, canon: "duplicate " + strconv.Quote(key) + strconv.Itoa(seen[key]), ambiguous: i18n.T("duplicitní klíč")})
			}
			domain, _, _ := strings.Cut(key, " ")
			var err error
			switch {
			case !isPackage:
				if err = add(key, "", k, root.Content[i+1]); err == nil {
					d.units[len(d.units)-1].script = key
				}
			case v != nil && v.Kind == yaml.SequenceNode && len(v.Content) > 0:
				err = items(key, v)
			case v != nil && v.Kind == yaml.MappingNode && domain == "script" && len(v.Content) > 0:
				// Splitting the mapping must not lose the checks made on it.
				ids := map[string]bool{}
				for j := 0; err == nil && j+1 < len(v.Content); j += 2 {
					switch id := resolve(v.Content[j]); {
					case id == nil || id.Kind != yaml.ScalarNode:
						d.units = append(d.units, unit{key: key, canon: "complex " + strconv.Itoa(j), ambiguous: i18n.T("klíč není prostý text")})
					case ids[id.Value] && id.Value != "<<":
						d.units = append(d.units, unit{key: key, canon: "duplicate " + strconv.Quote(key+"/"+id.Value), ambiguous: i18n.T("duplicitní klíč")})
					default:
						ids[id.Value] = true
					}
					if err = add(key, key, v.Content[j], v.Content[j+1]); err == nil {
						if id := resolve(v.Content[j]); id != nil && id.Kind == yaml.ScalarNode {
							d.units[len(d.units)-1].script = id.Value
						}
					}
				}
			default:
				err = add(key, "", k, root.Content[i+1])
			}
			if err != nil {
				return d, err
			}
		}
		return d, nil
	case isPackage && !(root.Kind == yaml.ScalarNode && root.ShortTag() == "!!null"):
		return d, errors.New(i18n.T("balíček musí být seznam klíčů"))
	case root.Kind == yaml.ScalarNode && root.ShortTag() == "!!null":
		return d, nil
	default:
		return d, add("", "", root)
	}
}

// changedUnits returns every unit present on one side only. Removed units are
// included: taking a protected automation away is a change too.
func changedUnits(before, after document) []unit {
	count := map[string]int{}
	for _, u := range before.units {
		count[u.canon]++
	}
	for _, u := range after.units {
		count[u.canon]--
	}
	var out []unit
	for _, u := range append(slices.Clone(before.units), after.units...) {
		if count[u.canon] != 0 {
			out = append(out, u)
		}
	}
	return out
}

// checkTags compares custom tags before and after as (place, tag, value). A new
// !secret, !include or !env_var could copy a secret or another file into
// something visible; other new tags are not understood and therefore refused.
func checkTags(before, after document) error {
	count := map[tagged]int{}
	for _, t := range before.tags {
		count[t]++
	}
	for _, t := range after.tags {
		if count[t]--; count[t] >= 0 {
			continue
		}
		if t.tag == "!secret" || t.tag == "!env_var" || strings.HasPrefix(t.tag, "!include") {
			return errors.New(i18n.T("návrh přidává nebo přesouvá odkaz !secret, !include nebo !env_var"))
		}
		return errors.New(i18n.T("návrh přidává neznámou YAML značku"))
	}
	return nil
}

// fold lower-cases and drops diacritics, precomposed or combining, and
// invisible characters.
func fold(s string) string {
	return diacritics.Replace(strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Mn, unicode.Cf) {
			return -1
		}
		return unicode.ToLower(r)
	}, s))
}

var diacritics = strings.NewReplacer(
	"á", "a", "č", "c", "ď", "d", "é", "e", "ě", "e", "í", "i", "ň", "n", "ó", "o",
	"ř", "r", "š", "s", "ť", "t", "ú", "u", "ů", "u", "ý", "y", "ž", "z")
