package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// item is one content to search: a file, a Git object or a name.
type item struct {
	data   []byte
	places []place
	name   bool // data is the name of a file, branch or tag
	header bool // data is a commit or tag object
}

// place is where an item is: path is what the allow list names.
type place struct{ path, label string }

type finding struct {
	item, line  int
	kind, value string // an empty value cannot be listed as accepted
}

// git runs one command; anything on stderr counts as a failure too, because
// that is how ls-files reports a directory it could not open.
func git(dir string, args ...string) ([]byte, error) { return gitInput(dir, nil, args...) }

func gitInput(dir string, stdin io.Reader, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	// No inherited setting may point git elsewhere, swap objects or download them.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR":
		default:
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1")
	var out, errs bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, &out, &errs
	if err := cmd.Run(); err != nil || errs.Len() > 0 {
		return nil, fmt.Errorf("git %s failed: %s", args[0], firstLine(errs.String()))
	}
	return out.Bytes(), nil
}

func firstLine(s string) string { line, _, _ := strings.Cut(s, "\n"); return line }

func fields0(raw []byte) []string {
	s := strings.TrimSuffix(string(raw), "\x00")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\x00")
}

type collection struct {
	items []item
	names map[string]bool
}

// collect returns everything there is to search.
func collect(target string) ([]item, bool, error) {
	c := &collection{names: map[string]bool{}}
	_, err := os.Lstat(filepath.Join(target, ".git"))
	repo := err == nil
	var files []string
	if repo {
		shallow, err := git(target, "rev-parse", "--is-shallow-repository")
		if err != nil || strings.TrimSpace(string(shallow)) != "false" {
			return nil, false, errors.New("the repository is shallow or unreadable, the whole history cannot be checked")
		}
		listed, err := git(target, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if err != nil {
			return nil, false, err
		}
		files = fields0(listed)
	} else {
		for _, question := range []string{"--is-inside-work-tree", "--is-inside-git-dir", "--is-bare-repository"} {
			if answer, err := git(target, "rev-parse", question); err == nil && strings.TrimSpace(string(answer)) == "true" {
				return nil, false, errors.New("give the top directory of a repository with a working copy, otherwise the history is not checked")
			}
		}
		err := filepath.WalkDir(target, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return errors.New("the directory cannot be walked completely")
			}
			if d.Name() == ".git" {
				return errors.New("the directory holds a nested repository whose history cannot be checked")
			}
			if !d.IsDir() {
				rel, err := filepath.Rel(target, path)
				files = append(files, rel)
				return err
			}
			return nil
		})
		if err != nil {
			return nil, false, err
		}
	}
	for _, f := range files {
		if err := c.addFile(target, f, repo); err != nil {
			return nil, false, err
		}
	}
	if repo {
		if err := c.addHistory(target); err != nil {
			return nil, false, err
		}
	}
	names := make([]string, 0, len(c.names))
	for n := range c.names {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		c.items = append(c.items, item{data: []byte(n), name: true,
			places: []place{{"(name)", "file or branch name " + n}}})
	}
	return c.items, repo, nil
}

func (c *collection) addFile(target, path string, repo bool) error {
	c.names[path] = true
	full := filepath.Join(target, path)
	info, err := os.Lstat(full)
	var data []byte
	label := path
	switch {
	case errors.Is(err, os.ErrNotExist) && repo:
		return nil // deleted in the working copy; the history has it
	case err != nil:
		return errors.New("the file cannot be read")
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(full)
		if err != nil {
			return errors.New("the link cannot be read")
		}
		data, label = []byte(link), path+" (odkaz)"
	case info.Mode().IsRegular():
		if data, err = os.ReadFile(full); err != nil {
			return fmt.Errorf("the file cannot be read: %w", err)
		}
	default:
		return errors.New("the directory holds something that cannot be checked (nested repository, pipe, device)")
	}
	c.items = append(c.items, item{data: data, places: []place{{path, label}}})
	return nil
}

// addHistory adds every object reachable from a branch, tag or note.
func (c *collection) addHistory(target string) error {
	// Every name each commit and merge gave to each content.
	raw, err := git(target, "log", "--all", "-m", "--root", "--raw", "-z", "--no-abbrev", "--no-renames", "--pretty=format:")
	if err != nil {
		return err
	}
	paths := map[string]map[string]bool{}
	add := func(sha, path string) {
		if paths[sha] == nil {
			paths[sha] = map[string]bool{}
		}
		paths[sha][path] = true
		c.names[path] = true
	}
	tokens := fields0(raw)
	for i := 0; i < len(tokens); i++ {
		meta := strings.Fields(strings.TrimLeft(tokens[i], "\n"))
		if len(meta) == 0 {
			continue
		}
		if len(meta) != 5 || !strings.HasPrefix(meta[0], ":") || i+1 >= len(tokens) {
			return errors.New("the history listing is not understood")
		}
		if meta[0] == ":160000" || meta[1] == "160000" {
			return errors.New("the history holds a submodule, whose content cannot be checked")
		}
		i++
		if strings.Trim(meta[3], "0") != "" {
			add(meta[3], tokens[i])
		}
	}

	objects, err := git(target, "rev-list", "--objects", "--all")
	if err != nil {
		return err
	}
	var ids bytes.Buffer
	named := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(objects)), "\n") {
		sha, path, _ := strings.Cut(line, " ")
		if sha == "" {
			continue
		}
		ids.WriteString(sha + "\n")
		if path != "" {
			named[sha] = path
			c.names[path] = true
		}
	}
	batch, err := gitInput(target, &ids, "cat-file", "--batch")
	if err != nil {
		return err
	}
	for len(batch) > 0 {
		head, rest, ok := bytes.Cut(batch, []byte("\n"))
		meta := strings.Fields(string(head))
		if !ok || len(meta) != 3 {
			return errors.New("an object in the repository is missing or damaged")
		}
		sha, kind := meta[0], meta[1]
		size, err := strconv.Atoi(meta[2])
		if err != nil || size+1 > len(rest) {
			return errors.New("git did not read an object")
		}
		data := rest[:size]
		batch = rest[size+1:]
		short := "history " + sha[:8] + " "
		it := item{data: data}
		switch kind {
		case "tree":
			continue
		case "commit":
			it.header = true
			it.places = []place{{"(commit)", short + "(commit message and signature)"}}
		case "tag":
			it.header = true
			it.places = []place{{"(tag)", short + "(annotated tag)"}}
		case "blob":
			if paths[sha] == nil {
				add(sha, named[sha])
			}
			for path := range paths[sha] {
				it.places = append(it.places, place{path, short + path})
			}
		default:
			return errors.New("unknown object kind")
		}
		c.items = append(c.items, it)
	}
	refs, err := git(target, "for-each-ref", "--format=%(refname)")
	if err != nil {
		return err
	}
	for _, ref := range strings.Fields(string(refs)) {
		c.names[ref] = true
	}
	return nil
}

// Documentation forms, matched against the whole host or the whole password.
var (
	documentationHost = regexp.MustCompile(`^([A-Za-z0-9-]+\.)*(example\.(com|org|net|cz)|example|test|invalid)$`)
	placeholder       = regexp.MustCompile(`^(\$\{[A-Za-z_][A-Za-z0-9_]*\}|\$[A-Za-z_][A-Za-z0-9_]*|<[A-Za-z_ -]+>|\{\{ ?[A-Za-z_.]+ ?\}\}|\*{4,})$`)
)

var (
	// A password in a URL; the groups are the password and the host.
	urlPassword = regexp.MustCompile(`://[^\s/"'?#@]*:(\{\{[^{}]*\}\}|[^\s/"'?#]+)@([^\s/"'?#@:,()]+)`)
	email       = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	// Only at the start of a path, so internal/home/x.go is not one. A temporary
	// directory names the computer and the session it was made in just as well.
	homePath  = regexp.MustCompile(`(?:^|[^A-Za-z0-9_.~-])(/(?:Users|home|private/tmp|private/var/folders)/[A-Za-z0-9_](?:[A-Za-z0-9._-]*[A-Za-z0-9_-])?)`)
	keyHeader = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	keyFooter = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	// What makes the text between them key material.
	keyMaterial = regexp.MustCompile(`[A-Za-z0-9+/]{40,}`)
)

// A password with one of these may be a list whose last item only looks like the
// host of the URL, so no documentation host excuses it.
const listDelimiters = "@,;|"

// tokens: OpenAI and Anthropic, GitHub, Slack, AWS, Google, JWT (also Home
// Assistant), Cloudflare tunnel, age and the Hub's own (identity.NewToken).
// Group 1 is the token where a preceding character guards the start.
var tokens = func() []*regexp.Regexp {
	const b = `[A-Za-z0-9_-]`
	const start = `(?:^|[^A-Za-z0-9])`
	var list []*regexp.Regexp
	for _, p := range []string{
		`AGE-SECRET-KEY-(?:PQ-)?1[0-9A-Z]{40,}`,
		start + `(sk-(?:(?:proj|svcacct|admin|ant)-` + b + `{20,}|` + b + `{32,}))`,
		`gh[pousr]_[A-Za-z0-9_.-]{36,}`,
		`github_pat_[A-Za-z0-9_]{22,}`,
		start + `((?:xox[abposre]|xapp)-[A-Za-z0-9-]{20,})`,
		`hooks\.slack\.com/services/T[A-Z0-9]+/B[A-Z0-9]+/[A-Za-z0-9]{20,}`,
		`(?:AKIA|ASIA)[0-9A-Z]{16}`,
		`(?i:aws_secret_access_key)["']?\s*[:=]\s*["']?([A-Za-z0-9/+]{40})`,
		`AIza` + b + `{35}`,
		`GOCSPX-` + b + `{20,}`,
		`ya29\.` + b + `{30,}`,
		`eyJ` + b + `{5,}\.eyJ` + b + `{5,}\.` + b + `{10,}`,
		`eyJhIjoi[A-Za-z0-9+/=_-]{40,}`,
		`eyJ[A-Za-z0-9+/=_-]{100,}`,
		`hub(?:a|app|c|cl|i|n|p|r|s|sec)_` + b + `{43,}`,
	} {
		list = append(list, regexp.MustCompile(p))
	}
	return list
}()

func search(items []item, deny denyList, identities []string) []finding {
	var found []finding
	for i, it := range items {
		add := func(line int, kind, value string) { found = append(found, finding{i, line, kind, value}) }
		if bytes.IndexByte(it.data, 0) >= 0 {
			add(0, "binary", "") // compressed or another encoding: cannot be read
		}
		if it.header {
			identity(it.data, identities, func(role string) { add(0, "identity ("+role+")", "") })
		}
		for n, line := range strings.Split(string(it.data), "\n") {
			n++
			if it.name {
				n = 0
			}
			if deny.matches(line) {
				add(n, "deny-list", "")
			}
			// The password@host parts of the URLs that are reported. Nothing
			// else on the line is left out because of a URL.
			var reported []string
			for _, m := range urlPassword.FindAllStringSubmatchIndex(line, -1) {
				password, host := line[m[2]:m[3]], strings.TrimRight(line[m[4]:m[5]], ".;")
				if placeholder.MatchString(password) ||
					documentationHost.MatchString(host) && !strings.ContainsAny(password, listDelimiters) {
					continue
				}
				add(n, "url-password", line[m[0]:m[1]])
				reported = append(reported, password+"@"+host)
			}
			for _, address := range email.FindAllString(line, -1) {
				lower := strings.ToLower(address)
				host := lower[strings.LastIndex(lower, "@")+1:]
				if !slices.Contains(reported, address) && !documentationHost.MatchString(host) &&
					host != "users.noreply.github.com" && !slices.Contains(identities, lower) {
					add(n, "email", address)
				}
			}
			for _, m := range homePath.FindAllStringSubmatch(line, -1) {
				add(n, "home-path", m[1])
			}
			for _, re := range tokens {
				for _, m := range re.FindAllStringSubmatch(line, -1) {
					add(n, "token", m[len(m)-1])
				}
			}
		}
		privateKeys(it, add)
	}
	return found
}

// privateKeys reports every key header. The value is the whole block up to its
// END line, so a listed key excuses no other; a header without a readable body
// has no value and cannot be listed.
func privateKeys(it item, add func(line int, kind, value string)) {
	text := string(it.data)
	headers := keyHeader.FindAllStringIndex(text, -1)
	for i, h := range headers {
		next := len(text)
		if i+1 < len(headers) {
			next = headers[i+1][0]
		}
		value := ""
		if end := keyFooter.FindStringIndex(text[h[1]:next]); end != nil && keyMaterial.MatchString(text[h[1]:h[1]+end[0]]) {
			value = text[h[0] : h[1]+end[1]]
		}
		line := 0
		if !it.name {
			line = 1 + strings.Count(text[:h[0]], "\n")
		}
		add(line, "private-key", value)
	}
}

// identity reports the author, committer or tagger whose address was not made
// for publishing.
func identity(object []byte, allowed []string, bad func(role string)) {
	for _, line := range strings.Split(string(object), "\n") {
		if line == "" {
			return
		}
		role, rest, _ := strings.Cut(line, " ")
		if role != "author" && role != "committer" && role != "tagger" {
			continue
		}
		address := ""
		if from, to := strings.LastIndex(rest, "<"), strings.LastIndex(rest, ">"); from >= 0 && to > from {
			address = strings.ToLower(rest[from+1 : to])
		}
		if !strings.HasSuffix(address, "@users.noreply.github.com") && !slices.Contains(allowed, address) {
			bad(role)
		}
	}
}

const noGitleaks = "publish-check: gitleaks is not installed, its rules were not applied"

// gitleaks runs the default rules over copies of the items; what it reports goes
// through the same allow list as the rest.
func gitleaks(items []item) ([]finding, string, error) {
	program := os.Getenv("HUB_PUBLISH_GITLEAKS")
	if program == "" {
		program = "gitleaks"
	}
	if _, err := exec.LookPath(program); err != nil {
		return nil, noGitleaks, nil
	}
	work, err := os.MkdirTemp("", "publishcheck")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(work)
	dir := filepath.Join(work, "scan")
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, "", err
	}
	for i, it := range items {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), it.data, 0o600); err != nil {
			return nil, "", err
		}
	}
	reportFile := filepath.Join(work, "report.json")
	cmd := exec.Command(program, "dir", dir, "--no-banner", "--exit-code", "3", "--ignore-gitleaks-allow",
		"--report-format", "json", "--report-path", reportFile)
	cmd.Dir = work // no configuration or ignore file of the checked tree
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GITLEAKS_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	err = cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return nil, "publish-check: checked with gitleaks too", nil
	case !errors.As(err, &exit) || exit.ExitCode() != 3:
		return nil, "", fmt.Errorf("gitleaks failed: %w", err)
	}
	raw, err := os.ReadFile(reportFile)
	var leaks []struct {
		RuleID, Secret, File string
		StartLine            int
	}
	if err == nil {
		err = json.Unmarshal(raw, &leaks)
	}
	if err != nil || len(leaks) == 0 {
		return nil, "", errors.New("gitleaks reports findings, but its report cannot be read")
	}
	var found []finding
	for _, l := range leaks {
		i, err := strconv.Atoi(filepath.Base(l.File))
		if err != nil || i < 0 || i >= len(items) {
			return nil, "", errors.New("gitleaks reports a file I do not know")
		}
		if goSumLine(items[i], l.StartLine) {
			continue
		}
		found = append(found, finding{i, l.StartLine, "gitleaks:" + l.RuleID, l.Secret})
	}
	return found, "publish-check: checked with gitleaks too", nil
}

var goSum = regexp.MustCompile(`^\S+ v\S+ h1:[A-Za-z0-9+/]{43}=$`)

// goSumLine: a module checksum in the file whose path is exactly go.sum.
func goSumLine(it item, line int) bool {
	for _, p := range it.places {
		if p.path != "go.sum" {
			return false
		}
	}
	lines := strings.Split(string(it.data), "\n")
	return len(it.places) > 0 && line >= 1 && line <= len(lines) && goSum.MatchString(lines[line-1])
}
