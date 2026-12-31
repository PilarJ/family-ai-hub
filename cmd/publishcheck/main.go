// Command publishcheck fails when a directory or Git repository holds something
// that must not be published. It is run through scripts/publish-check.sh.
//
//	publishcheck [-root DIR] [--deny FILE | --no-deny] [--allow FILE] [--allow-email ADDRESS]... DIR
//	publishcheck [-root DIR] --list-deny
//
// It reads every file (tracked and not ignored ones in a repository) and, in a
// repository, the whole history: old and deleted files and their names, commit
// and tag messages, notes, author, committer and tagger. It looks for e-mail
// addresses, home paths, private keys, tokens of known formats, passwords in
// URLs and the entries of a deny list, and runs gitleaks when it is installed.
//
// Nothing is waved through by its look, except documentation forms: the hosts
// example.com/org/net/cz and *.example, *.test, *.invalid, a password that is a
// whole placeholder, and GitHub's noreply addresses. Every other accepted hit is
// one line in the allow list (by default scripts/publish-allow.txt):
//
//	path <tab> kind <tab> SHA-256 of the exact string <tab> reason
//
// A password is not excused by a documentation host when it holds @ or a list
// delimiter. The value of a private key is its whole block up to the END line;
// a header without a readable body cannot be listed, nor can hits of the deny
// list, binary files and identities. The deny list and the text are compared
// after NFKC and case folding.
//
// Whatever cannot be checked is a failure. A finding names the kind, the place
// and the hash, never the value. Exit: 0 clean, 1 findings, 2 not checked.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

type options struct {
	root, deny, allow, target string
	noDeny, listDeny          bool
	emails                    []string
}

func main() {
	code, err := run(os.Args[1:], os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "publish-check:", err)
		code = 2
	}
	os.Exit(code)
}

func run(args []string, out io.Writer) (int, error) {
	o := options{emails: []string{"noreply@github.com", "noreply@anthropic.com"}}
	fs := flag.NewFlagSet("publish-check", flag.ContinueOnError)
	fs.StringVar(&o.root, "root", ".", "checkout the lists are taken from")
	fs.StringVar(&o.deny, "deny", "", "deny list")
	fs.StringVar(&o.allow, "allow", "", "allow list")
	fs.BoolVar(&o.noDeny, "no-deny", false, "do not look for the deny list")
	fs.BoolVar(&o.listDeny, "list-deny", false, "print the deny list that would be used")
	fs.Func("allow-email", "identity that may be in the history", func(s string) error {
		o.emails = append(o.emails, strings.ToLower(s))
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return 2, nil // the flag set has said why
	}

	var deny denyList
	switch {
	case o.noDeny:
		if o.deny != "" || o.listDeny {
			return 0, errors.New("--no-deny cannot be combined with --deny or --list-deny")
		}
	default:
		var err error
		if o.deny, err = findDeny(o); err != nil {
			return 0, err
		}
		if deny, err = readDeny(o.deny); err != nil {
			return 0, err
		}
	}
	if o.listDeny {
		if fs.NArg() != 0 {
			return 0, errors.New("--list-deny takes no directory")
		}
		fmt.Fprintln(out, o.deny)
		return 0, nil
	}
	if fs.NArg() != 1 {
		return 0, errors.New("give exactly one directory")
	}
	target, err := realDir(fs.Arg(0))
	if err != nil {
		return 0, err
	}
	o.target = target

	allowed, err := readAllow(o)
	if err != nil {
		return 0, err
	}
	items, repo, err := collect(o.target)
	if err != nil {
		return 0, err
	}
	if !repo && o.deny != "" && within(o.deny, o.target) {
		return 0, errors.New("the deny list lies in the checked directory")
	}
	found := search(items, deny, o.emails)
	leaks, note, err := gitleaks(items)
	if err != nil {
		return 0, err
	}
	return report(out, o, items, append(found, leaks...), allowed, note), nil
}

func realDir(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err == nil {
		abs, err = filepath.EvalSymlinks(abs)
	}
	if err != nil {
		return "", fmt.Errorf("the directory does not exist: %s", path)
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", path)
	}
	return abs, nil
}

func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// findDeny: --deny, $HUB_PUBLISH_DENY, .publish-deny of this checkout or of the
// main checkout of this worktree.
func findDeny(o options) (string, error) {
	path := o.deny
	if path == "" {
		path = os.Getenv("HUB_PUBLISH_DENY")
	}
	if path == "" {
		candidates := []string{filepath.Join(o.root, ".publish-deny")}
		if common, err := git(o.root, "rev-parse", "--git-common-dir"); err == nil {
			dir := strings.TrimSpace(string(common))
			if !filepath.IsAbs(dir) {
				dir = filepath.Join(o.root, dir)
			}
			candidates = append(candidates, filepath.Join(filepath.Dir(dir), ".publish-deny"))
		}
		for _, c := range candidates {
			if _, err := os.Lstat(c); err == nil {
				path = c
				break
			}
		}
	}
	if path == "" {
		return "", errors.New("the deny list (.publish-deny) is missing; without it only with --no-deny")
	}
	real, err := filepath.Abs(path)
	if err == nil {
		real, err = filepath.EvalSymlinks(real)
	}
	if err != nil {
		return "", fmt.Errorf("the deny list does not exist: %s", path)
	}
	if _, err := git(filepath.Dir(real), "ls-files", "--error-unmatch", "--", filepath.Base(real)); err == nil {
		return "", errors.New("the deny list is in Git; remove it (git rm --cached), it would give everything away")
	}
	return real, nil
}

type denyList struct{ texts, words []string }

func readDeny(path string) (denyList, error) {
	var d denyList
	raw, err := os.ReadFile(path)
	if err != nil {
		return d, fmt.Errorf("the deny list cannot be read: %w", err)
	}
	if !utf8.Valid(raw) || strings.ContainsRune(string(raw), 0) {
		return d, errors.New("the deny list is not plain UTF-8 text")
	}
	for _, line := range strings.Split(strings.TrimPrefix(string(raw), "\ufeff"), "\n") {
		line = normalise(strings.TrimRight(line, " \t\r"))
		word, isWord := strings.CutPrefix(line, "word:")
		switch {
		case line == "" || strings.HasPrefix(strings.TrimSpace(line), "#"):
		case isWord && word != "":
			d.words = append(d.words, word)
		case !isWord:
			d.texts = append(d.texts, line)
		}
	}
	if len(d.texts)+len(d.words) == 0 {
		return d, fmt.Errorf("the deny list is empty: %s", path)
	}
	return d, nil
}

// normalise makes texts comparable whatever way their letters are written: NFKC
// (a letter and its combining mark become one), then case folding.
func normalise(s string) string {
	return cases.Fold().String(norm.NFKC.String(s))
}

func (d denyList) matches(line string) bool {
	line = normalise(line)
	for _, t := range d.texts {
		if strings.Contains(line, t) {
			return true
		}
	}
	isWord := func(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }
	for _, w := range d.words {
		for from := 0; ; {
			i := strings.Index(line[from:], w)
			if i < 0 {
				break
			}
			start := from + i
			before, _ := utf8.DecodeLastRuneInString(line[:start])
			after, _ := utf8.DecodeRuneInString(line[start+len(w):])
			if !isWord(before) && !isWord(after) {
				return true
			}
			from = start + 1
		}
	}
	return false
}

type allowKey struct{ path, kind, sum string }

type allowEntry struct {
	line int
	used bool
}

type allowList struct {
	file    string
	entries map[allowKey]*allowEntry
}

func readAllow(o options) (allowList, error) {
	a := allowList{file: o.allow, entries: map[allowKey]*allowEntry{}}
	if a.file == "" {
		a.file = filepath.Join(o.root, "scripts", "publish-allow.txt")
		if _, err := os.Lstat(a.file); errors.Is(err, os.ErrNotExist) {
			return a, nil // nothing is accepted
		}
	}
	f, err := os.Open(a.file)
	if err != nil {
		return a, fmt.Errorf("the allow list cannot be read: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		col := strings.Split(line, "\t")
		if len(col) != 4 || col[0] == "" || col[1] == "" || len(col[2]) != sha256.Size*2 || strings.TrimSpace(col[3]) == "" {
			return a, fmt.Errorf("%s:%d: expected path, kind, SHA-256 and reason separated by tabs", a.file, n)
		}
		a.entries[allowKey{col[0], col[1], col[2]}] = &allowEntry{line: n}
	}
	return a, sc.Err()
}

func hashOf(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

// report prints every finding that is not listed, once per path it has.
func report(out io.Writer, o options, items []item, found []finding, a allowList, note string) int {
	// A name that is itself a finding is not printed anywhere.
	var hidden []string
	for _, f := range found {
		if it := items[f.item]; it.name {
			hidden = append(hidden, string(it.data))
		}
	}
	slices.SortFunc(hidden, func(x, y string) int { return len(y) - len(x) })
	lines := map[string]bool{}
	for _, f := range found {
		for _, p := range items[f.item].places {
			hash := ""
			if f.value != "" {
				sum := hashOf(f.value)
				if e := a.entries[allowKey{p.path, f.kind, sum}]; e != nil {
					e.used = true
					continue
				}
				hash = "  sha256:" + sum
			}
			label := p.label
			for _, h := range hidden {
				label = strings.ReplaceAll(label, h, "<name hidden>")
			}
			if f.line > 0 {
				label = fmt.Sprintf("%s:%d", label, f.line)
			}
			lines[fmt.Sprintf("  %s  %s%s", f.kind, label, hash)] = true
		}
	}

	code := 0
	sorted := make([]string, 0, len(lines))
	for l := range lines {
		sorted = append(sorted, l)
	}
	slices.Sort(sorted)
	for _, l := range sorted {
		fmt.Fprintln(out, l)
	}
	if len(sorted) > 0 {
		fmt.Fprintf(out, "publish-check: FINDINGS (%d), do not publish: %s\n", len(sorted), o.target)
		code = 1
	} else {
		fmt.Fprintf(out, "publish-check: no findings: %s (%d items)\n", o.target, len(items))
	}
	var unused []int
	for k, e := range a.entries {
		// Without gitleaks its entries cannot have been used.
		if !e.used && (note != noGitleaks || !strings.HasPrefix(k.kind, "gitleaks:")) {
			unused = append(unused, e.line)
		}
	}
	slices.Sort(unused)
	for _, n := range unused {
		fmt.Fprintf(out, "publish-check: unused allow entry: %s:%d \n", a.file, n)
	}
	fmt.Fprintln(out, note)
	if o.noDeny {
		fmt.Fprintln(out, "publish-check: WARNING: own names, domains and addresses were NOT checked (--no-deny)")
	}
	return code
}
