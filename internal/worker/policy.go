package worker

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// DefaultAllowedFiles are the only Home Assistant files a proposal may touch.
var DefaultAllowedFiles = []string{"automations.yaml", "scripts.yaml", "scenes.yaml", "packages/*.yaml"}

// deniedPatterns are matched against lower-case text without Czech diacritics.
// They are a safety net for automatic deployment, not a replacement for the
// human approval: a determined template could spell around them.
var deniedPatterns = []struct{ pattern, reason string }{
	{`\bclimate\b|thermostat|heating|topeni|\bkotel|tepeln\w*[ _]cerpadl|heat[ _]?pump`, i18n.T("topení a klimatizace")},
	{`\block\b|\bunlock\b|\bzamek|\bzamk|alarm_control_panel`, i18n.T("zámky a zabezpečení")},
	{`inverter|stridac|\bmenic|\bfve|photovolt|fotovolt|solax|goodwe|victron|\bdeye|sofar|growatt|grid_export|battery_charge`, i18n.T("ochrany měniče a FVE")},
	{`shell_command|command_line|python_script|pyscript|rest_command|\bhassio\b|homeassistant\.(restart|stop)`, i18n.T("spouštění příkazů a správa systému")},
}

// reloadablePackageKeys are the only top-level keys allowed in packages: the
// applier can reload these, and other keys could change far more than asked.
var reloadablePackageKeys = []string{"automation", "script", "scene", "template"}

// Policy decides which changes may be proposed and deployed.
type Policy struct {
	allowed []string
	denied  []deny
	auto    map[string]bool // entities that may be changed automatically
}

type deny struct {
	re     *regexp.Regexp
	reason string
}

// NewPolicy uses DefaultAllowedFiles when allowed is empty. Keywords extend the
// built-in denylist.
func NewPolicy(allowed, keywords []string) Policy {
	if len(allowed) == 0 {
		allowed = DefaultAllowedFiles
	}
	p := Policy{allowed: allowed}
	for _, d := range deniedPatterns {
		p.denied = append(p.denied, deny{regexp.MustCompile(d.pattern), d.reason})
	}
	for _, k := range keywords {
		if k = fold(strings.TrimSpace(k)); k != "" {
			p.denied = append(p.denied, deny{regexp.MustCompile(regexp.QuoteMeta(k)), i18n.T("vlastní zakázané slovo")})
		}
	}
	return p
}

// CheckPath accepts clean relative YAML paths matching the allowlist. Secrets,
// hidden files and storage are refused whatever the allowlist says.
func (p Policy) CheckPath(name string) error {
	if name == "" || name != path.Clean(name) || path.IsAbs(name) || strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf(i18n.T("neplatná cesta %q"), name)
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return fmt.Errorf(i18n.T("skrytý soubor nebo složka: %q"), name)
		}
	}
	base := strings.ToLower(path.Base(name))
	ext := path.Ext(base)
	if base == "secrets.yaml" || base == "secrets.yml" || (ext != ".yaml" && ext != ".yml") {
		return fmt.Errorf(i18n.T("zakázaný soubor %q"), name)
	}
	for _, pattern := range p.allowed {
		if ok, _ := path.Match(pattern, name); ok {
			return nil
		}
	}
	return fmt.Errorf(i18n.T("soubor %q není na seznamu povolených"), name)
}

// Validate checks a proposed change. Every problem is reported. The content is
// judged as parsed YAML, never as lines of text; what cannot be parsed or is
// ambiguous is refused. Only changed units count, so existing protected
// automations do not block edits elsewhere.
func (p Policy) Validate(files []domain.FileChange) domain.Validation {
	var paths, yaml, denied, opaque, secrets []string
	size, seen := 0, map[string]bool{}
	for _, f := range files {
		if err := p.CheckPath(f.Path); err != nil {
			paths = append(paths, err.Error())
		}
		if seen[f.Path] {
			paths = append(paths, i18n.T("soubor uveden dvakrát: ")+f.Path)
		}
		seen[f.Path] = true
		size += len(deref(f.Before)) + len(deref(f.After))
		if len(deref(f.Before))+len(deref(f.After)) > domain.MaxProposalBytes {
			continue // reported below, not worth parsing
		}
		if same(f.Before, f.After) {
			paths = append(paths, i18n.T("beze změny: ")+f.Path)
			continue
		}
		before, err := analyse(f.Path, deref(f.Before))
		if err != nil {
			yaml = append(yaml, f.Path+i18n.T(" (původní obsah): ")+err.Error())
			continue
		}
		after, err := analyse(f.Path, deref(f.After))
		if err != nil {
			yaml = append(yaml, f.Path+": "+err.Error())
			continue
		}
		isPackage := strings.HasPrefix(f.Path, "packages/")
		found := map[string]bool{}
		report := func(list *[]string, msg string) {
			if !found[msg] {
				found[msg] = true
				*list = append(*list, f.Path+": "+msg)
			}
		}
		text := []string{f.Path}
		for _, u := range changedUnits(before, after) {
			if u.ambiguous != "" {
				report(&yaml, u.ambiguous)
			}
			if domainName, _, _ := strings.Cut(u.key, " "); isPackage && !slices.Contains(reloadablePackageKeys, domainName) {
				report(&denied, fmt.Sprintf(i18n.T("klíč %q vyžaduje ruční nasazení"), truncate(u.key, 60)))
			}
			for _, reason := range u.opaque {
				report(&opaque, i18n.T("cíl nelze ověřit (")+reason+i18n.T("), takovou změnu nasaďte ručně"))
			}
			text = append(text, u.key)
			text = append(text, u.text...)
		}
		folded := fold(strings.Join(text, "\n"))
		for _, d := range p.denied {
			if d.re.MatchString(folded) {
				report(&denied, d.reason+i18n.T(" se nenasazují automaticky"))
			}
		}
		if err := checkTags(before, after); err != nil {
			report(&secrets, err.Error())
		}
	}
	if len(files) == 0 {
		paths = append(paths, i18n.T("návrh neobsahuje žádný soubor"))
	}
	if size > domain.MaxProposalBytes {
		paths = append(paths, i18n.T("návrh je příliš velký"))
	}
	v := domain.Validation{OK: true}
	for _, c := range []struct {
		name     string
		problems []string
	}{{pathsCheck, paths}, {yamlCheck, yaml}, {i18n.T("zakázané oblasti"), denied}, {i18n.T("ověřitelný cíl"), opaque}, {secretsCheck, secrets}} {
		v.Checks = append(v.Checks, domain.Check{Name: c.name, OK: len(c.problems) == 0, Detail: truncate(strings.Join(c.problems, "; "), 1000)})
		v.OK = v.OK && len(c.problems) == 0
	}
	return v
}

// Checks that judge the proposal itself. Failing one makes it invalid; failing
// any other check only means a person has to deploy it.
var yamlCheck = i18n.T("tvar YAML")

var secretsCheck = i18n.T("odkazy na tajné údaje")

var pathsCheck = i18n.T("povolené soubory")

// invalid reports whether the proposal is unusable even for manual deployment.
func invalid(v domain.Validation) bool {
	return slices.ContainsFunc(v.Checks, func(c domain.Check) bool {
		return !c.OK && slices.Contains([]string{pathsCheck, yamlCheck, secretsCheck}, c.Name)
	})
}

// problems joins the failed checks into one message.
func problems(v domain.Validation) string {
	var out []string
	for _, c := range v.Checks {
		if !c.OK {
			out = append(out, c.Name+": "+c.Detail)
		}
	}
	return truncate(strings.Join(out, "; "), 1500)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func same(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func truncate(s string, runes int) string {
	r := []rune(s)
	if len(r) <= runes {
		return s
	}
	return string(r[:runes]) + "…"
}
