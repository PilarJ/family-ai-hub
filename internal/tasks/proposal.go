package tasks

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"

	"github.com/aymanbagabas/go-udiff"
)

const maxProposalFiles = 100

func validPath(p string) bool {
	if p == "" || len(p) > 255 || !utf8.ValidString(p) || path.IsAbs(p) || path.Clean(p) != p ||
		strings.ContainsAny(p, `\:`) || strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		// Covers "..", hidden files and Home Assistant's .storage.
		if strings.HasPrefix(seg, ".") || strings.EqualFold(seg, "secrets.yaml") || strings.EqualFold(seg, "secrets.yml") {
			return false
		}
	}
	return true
}

var (
	credentialRe = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----` +
		`|\bAKIA[0-9A-Z]{16}\b` +
		`|\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}` +
		`|\b(sk-|ghp_|github_pat_|xox[abp]-|hubn_)[A-Za-z0-9_-]{20,}` +
		`|\bBearer [A-Za-z0-9._~+/-]{20,}` +
		`|://[^/\s:@'"]+:[^/\s@'"]+@`)
	// A YAML or env style assignment to a key whose name ends like a secret.
	assignmentRe = regexp.MustCompile(`(?im)^[\s-]*["']?[\w.-]*(?:password|passwd|api_?key|token|client_secret|secret_key)["']?[ \t]*[:=][ \t]*(\S.*)$`)
)

func containsCredential(content string) bool {
	if credentialRe.MatchString(content) {
		return true
	}
	for _, m := range assignmentRe.FindAllStringSubmatch(content, -1) {
		v := strings.TrimSpace(m[1])
		// References and placeholders are the accepted way to use secrets.
		if strings.HasPrefix(v, "!secret") || strings.HasPrefix(v, "!env_var") || strings.HasPrefix(v, "#") ||
			strings.Contains(v, "{{") || strings.Contains(v, "{%") {
			continue
		}
		v = strings.Trim(v, `"'`)
		if len(v) >= 4 && !slices.Contains([]string{"true", "false", "null", "none"}, strings.ToLower(v)) {
			return true
		}
	}
	return false
}

// diffContent drops the diff markers, so added and context lines read as the
// file does.
func diffContent(diff string) string {
	lines := strings.Split(diff, "\n")
	for i, line := range lines {
		if line != "" && strings.ContainsRune("+- ", rune(line[0])) {
			lines[i] = line[1:]
		}
	}
	return strings.Join(lines, "\n")
}

// A quoted literal assigned to a secret-like name in source code, optionally
// with a type annotation. Calls and variables are not literals.
var literalRe = regexp.MustCompile(`(?i)(?:password|passwd|api_?key|token|client_secret|secret_key)["'\]]?` +
	`(?:\s+string|\s*:\s*\w+)?\s*(?::=|=>|=|:)\s*(?:"([^"]*)"|'([^']*)'|` + "`([^`]*)`)")

var placeholders = []string{"example", "changeme", "xxx", "${", "{{"}

// diffContainsCredential checks the added lines of a code diff. Code names
// variables "token" or "password" all the time, so unlike for configuration
// files only a real looking literal counts.
func diffContainsCredential(diff string) bool {
	if credentialRe.MatchString(diff) { // well-known keys must not leak through context lines either
		return true
	}
	for _, line := range strings.Split(diff, "\n") {
		if added, ok := strings.CutPrefix(line, "+"); ok && codeContainsCredential(added) {
			return true
		}
	}
	return false
}

// codeContainsCredential is the rule for source code and program output, where
// words like "token: expired" are ordinary text.
func codeContainsCredential(text string) bool {
	if credentialRe.MatchString(text) {
		return true
	}
	for _, m := range literalRe.FindAllStringSubmatch(text, -1) {
		v := m[1] + m[2] + m[3] // only one group matched
		if utf8.RuneCountInString(v) > 7 && !slices.ContainsFunc(placeholders, func(p string) bool {
			return strings.Contains(strings.ToLower(v), p)
		}) {
			return true
		}
	}
	return false
}

var redacted = i18n.T("[text odstraněn: vypadal jako přihlašovací údaj]")

// redactProse cleans the worker's free text. A failure report must still get
// through, so the text is replaced instead of refusing the result.
func redactProse(res domain.WorkResult) domain.WorkResult {
	safe := func(s string) string {
		if codeContainsCredential(s) {
			return redacted
		}
		return s
	}
	res.Summary, res.ErrorCode, res.ErrorMessage = safe(res.Summary), safe(res.ErrorCode), safe(res.ErrorMessage)
	res.ManualDeploy = safe(res.ManualDeploy)
	if res.Validation != nil {
		v := domain.Validation{OK: res.Validation.OK, Checks: slices.Clone(res.Validation.Checks)}
		for i, c := range v.Checks {
			v.Checks[i] = domain.Check{Name: safe(c.Name), OK: c.OK, Detail: safe(c.Detail)}
		}
		res.Validation = &v
	}
	return res
}

// jsonContainsCredential looks at decoded strings, so escaping hides nothing.
func jsonContainsCredential(raw json.RawMessage) bool {
	var v any
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return false // validity is checked by the caller
	}
	var walk func(key string, v any) bool
	walk = func(key string, v any) bool {
		switch x := v.(type) {
		case string:
			return codeContainsCredential(x) || codeContainsCredential(key+` = "`+x+`"`)
		case []any:
			return slices.ContainsFunc(x, func(e any) bool { return walk(key, e) })
		case map[string]any:
			for k, e := range x {
				if codeContainsCredential(k) || walk(k, e) {
					return true
				}
			}
		}
		return false
	}
	return walk("", v)
}

// checkFiles is the server's own validation of a proposal. An empty string
// means it passed; the reason never quotes file contents.
func checkFiles(taskType string, files []domain.FileChange) string {
	if len(files) == 0 || len(files) > maxProposalFiles {
		return i18n.T("návrh musí obsahovat 1 až 100 souborů")
	}
	seen := map[string]bool{}
	total, changed := 0, false
	for _, f := range files {
		if !validPath(f.Path) {
			return i18n.T("nepovolená cesta souboru")
		}
		if ext := path.Ext(f.Path); taskType == domain.TaskHAPropose && ext != ".yaml" && ext != ".yml" {
			return i18n.T("povoleny jsou jen soubory YAML")
		}
		key := strings.ToLower(f.Path)
		if seen[key] {
			return i18n.T("soubor je v návrhu dvakrát")
		}
		seen[key] = true
		if f.Before == nil && f.After == nil {
			return i18n.T("soubor bez původního i nového obsahu")
		}
		for _, c := range []*string{f.Before, f.After} {
			if c == nil {
				continue
			}
			total += len(*c)
			if total > domain.MaxProposalBytes {
				return i18n.T("návrh je příliš velký")
			}
			if !utf8.ValidString(*c) || strings.ContainsRune(*c, 0) {
				return i18n.T("soubor není textový")
			}
			if containsCredential(*c) {
				return i18n.T("obsah vypadá jako přihlašovací údaj")
			}
		}
		if f.Before == nil || f.After == nil || *f.Before != *f.After {
			changed = true
		}
	}
	if !changed {
		return i18n.T("návrh nic nemění")
	}
	return ""
}

// serverDiff is what the human sees; it is never taken from the worker.
func serverDiff(files []domain.FileChange) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b domain.FileChange) int { return strings.Compare(a.Path, b.Path) })
	var out strings.Builder
	side := func(label, p string, c *string) (string, string) {
		if c == nil {
			return "/dev/null", ""
		}
		return label + p, *c
	}
	for _, f := range sorted {
		fromName, from := side("a/", f.Path, f.Before)
		toName, to := side("b/", f.Path, f.After)
		d := udiff.Unified(fromName, toName, from, to)
		// An empty file appearing or disappearing has no hunks.
		if d == "" && (f.Before == nil) != (f.After == nil) {
			d = "--- " + fromName + "\n+++ " + toName + "\n"
		}
		out.WriteString(d)
	}
	return out.String()
}
