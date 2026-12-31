package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// minNeedle is the shortest value that can be searched for without false
// positives.
const minNeedle = 8

// needleLines returns the values of a list, one secret or canary per line. A
// shorter one is an error: skipping it would report it as not found.
func needleLines(paths ...string) ([]string, error) {
	var out []string
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for n := 1; sc.Scan(); n++ {
			s := strings.TrimSpace(sc.Text())
			if s == "" {
				continue
			}
			if len(s) < minNeedle {
				f.Close()
				return nil, fmt.Errorf("%s, line %d: the value is too short to search for", filepath.Base(path), n)
			}
			out = append(out, s)
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("the list of strings to search for is empty")
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// loadNeedles also searches each value in its base64 and URL-encoded form.
func loadNeedles(paths ...string) ([][]byte, error) {
	lines, err := needleLines(paths...)
	if err != nil {
		return nil, err
	}
	var out [][]byte
	for _, s := range lines {
		forms := []string{s, base64.StdEncoding.EncodeToString([]byte(s)), url.QueryEscape(s)}
		slices.Sort(forms)
		for _, v := range slices.Compact(forms) {
			out = append(out, []byte(v))
		}
	}
	return out, nil
}

// secretFile returns the lines to search for one secret kept in a file of its
// own, with or without a final newline. Of a secret of several lines the short
// ones are left out, but at least one has to be long enough.
func secretFile(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	name := filepath.Base(path)
	if err != nil {
		return nil, fmt.Errorf("the expected file with the secret value %s is missing or cannot be read", name)
	}
	var out []string
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSpace(line); len(line) >= minNeedle {
			out = append(out, line)
		}
	}
	switch {
	case len(strings.TrimSpace(string(raw))) == 0:
		return nil, fmt.Errorf("the expected file with the secret value %s is empty", name)
	case len(out) == 0:
		return nil, fmt.Errorf("the value in file %s is too short to search for", name)
	}
	return out, nil
}

// cmdNeedles adds secrets to a list of values to search for, each from a file
// of its own: hubtest needles -out LIST FILE...
func cmdNeedles(r *reporter, args []string) error {
	fl := flag.NewFlagSet("needles", flag.ContinueOnError)
	out := fl.String("out", "", "list to which the values are added")
	id := fl.String("id", "B03", "ID testu")
	if err := fl.Parse(args); err != nil {
		return err
	}
	r.check(*id, "the list of secret values to search for is complete", func() (string, error) {
		if fl.NArg() == 0 {
			return "", errors.New("no file with a secret value")
		}
		var lines []string
		for _, path := range fl.Args() {
			l, err := secretFile(path)
			if err != nil {
				return "", err
			}
			lines = append(lines, l...)
		}
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		// A leading newline: whatever is there may not end with one.
		_, err = f.WriteString("\n" + strings.Join(lines, "\n") + "\n")
		return fmt.Sprintf("%d files, %d lines", fl.NArg(), len(lines)), errors.Join(err, f.Close())
	})
	return nil
}

// plantedValues is what has to be found when it is put into a searched set: the
// values of the list, every secret file on its own and the passwords and tokens
// of the accounts. The last two do not come from the list, so a list that lost
// or glued a value does not find them.
func plantedValues(needles, files []string, envFile string) ([]string, error) {
	out, err := needleLines(needles...)
	if err != nil {
		return nil, err
	}
	for _, path := range files {
		lines, err := secretFile(path)
		if err != nil {
			return nil, err
		}
		out = append(out, lines...)
	}
	if envFile != "" {
		env, err := loadEnv(envFile)
		if err != nil {
			return nil, err
		}
		for _, a := range env.Accounts {
			for _, v := range []string{a.Password, a.PAT} {
				if v != "" {
					out = append(out, v)
				}
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// paths is a repeatable flag.
type paths []string

func (p *paths) String() string     { return strings.Join(*p, " ") }
func (p *paths) Set(v string) error { *p = append(*p, v); return nil }

// scanStream reports whether any needle occurs, keeping an overlap between
// chunks so that a match cannot hide on a boundary.
func scanStream(r io.Reader, needles [][]byte) (bool, int64, error) {
	longest := 0
	for _, n := range needles {
		longest = max(longest, len(n))
	}
	buf := make([]byte, 64<<10+longest)
	keep, total := 0, int64(0)
	for {
		n, err := r.Read(buf[keep:])
		total += int64(n)
		window := buf[:keep+n]
		for _, needle := range needles {
			if bytes.Contains(window, needle) {
				return true, total, nil
			}
		}
		if errors.Is(err, io.EOF) {
			return false, total, nil
		}
		if err != nil {
			return false, total, err
		}
		keep = min(longest-1, len(window))
		copy(buf, window[len(window)-keep:])
	}
}

// secretShapes is what a key or token looks like, whoever's it is.
var secretShapes = []*regexp.Regexp{
	regexp.MustCompile(`AGE-SECRET-KEY-1[0-9A-Z]{50,}`),
	regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----\s+[A-Za-z0-9+/]{40,}`),
	regexp.MustCompile(`hub[a-z]_[A-Za-z0-9_-]{40,}`),
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_-]{24,}`),
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{20,}\.eyJ[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{20,}`),
}

// shapeIn reports whether anything that looks like a secret occurs. Files over
// 4 MiB are not text of this project and are refused rather than skipped.
func shapeIn(r io.Reader) (bool, int64, error) {
	raw, err := io.ReadAll(io.LimitReader(r, 4<<20+1))
	if err == nil && len(raw) > 4<<20 {
		err = errors.New("the file is too large to check")
	}
	return slices.ContainsFunc(secretShapes, func(re *regexp.Regexp) bool { return re.Match(raw) }), int64(len(raw)), err
}

// cmdScan implements the A11 helper: hubtest scan -needles FILE PATH... ("-" is
// stdin). With -plant it also proves, value by value, that the search would
// have found each one in this very set.
func cmdScan(r *reporter, args []string) error {
	fl := flag.NewFlagSet("scan", flag.ContinueOnError)
	var needleFiles, secretFiles paths
	fl.Var(&needleFiles, "needles", "file with strings to search for, one per line (can be repeated)")
	fl.Var(&secretFiles, "secret", "file with one secret value to plant (with -plant, can be repeated)")
	plant := fl.Bool("plant", false, "check that a planted value is found in the set, each one separately")
	envFile := fl.String("env", "", "environment file whose passwords and tokens are planted too (with -plant)")
	label := fl.String("label", "files", "label of the searched set")
	id := fl.String("id", "A11", "ID testu")
	shapes := fl.Bool("shapes", false, "instead of known values search for anything that looks like a key")
	if err := fl.Parse(args); err != nil {
		return err
	}
	name, find, what := "no known test values: ", shapeIn, len(secretShapes)
	if !*shapes {
		needles, err := loadNeedles(needleFiles...)
		if err != nil {
			return err
		}
		find = func(r io.Reader) (bool, int64, error) { return scanStream(r, needles) }
		what = len(needles)
	} else {
		name = "nothing that looks like a key: "
	}
	r.check(*id, name+*label, func() (string, error) {
		var values []string
		if *plant {
			var err error
			if values, err = plantedValues(needleFiles, secretFiles, *envFile); err != nil {
				return "", err
			}
		}
		var hits []string
		var set bytes.Buffer // the copy the values are planted into
		files, total := 0, int64(0)
		one := func(name string, rd io.Reader) error {
			if *plant {
				rd = io.TeeReader(rd, &set)
			}
			found, n, err := find(rd)
			if err != nil {
				err = fmt.Errorf("%s: %w", name, err)
			}
			files, total = files+1, total+n
			if found {
				hits = append(hits, name)
			}
			return err
		}
		for _, root := range fl.Args() {
			if root == "-" {
				if err := one("stdin", os.Stdin); err != nil {
					return "", err
				}
				continue
			}
			err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if d.Name() == ".git" {
						return filepath.SkipDir
					}
					return nil
				}
				if !d.Type().IsRegular() {
					return nil
				}
				f, err := os.Open(p)
				if err != nil {
					return err
				}
				defer f.Close()
				return one(p, f)
			})
			if err != nil {
				return "", err
			}
		}
		if total == 0 {
			return "", errors.New("the searched set is empty, the result would prove nothing")
		}
		if len(hits) > 0 {
			return "", fmt.Errorf("found in: %s", strings.Join(hits, ", "))
		}
		detail := fmt.Sprintf("%d files, %d bytes, %d patterns", files, total, what)
		if *plant {
			missed := 0
			for _, v := range values {
				found, _, err := find(io.MultiReader(bytes.NewReader(set.Bytes()), strings.NewReader("\n x "+v+" x\n")))
				if err != nil {
					return "", err
				}
				if !found {
					missed++
				}
			}
			if missed > 0 {
				return "", fmt.Errorf("after planting into the set %d of %d values were not found: the search list is built wrongly", missed, len(values))
			}
			detail += fmt.Sprintf(", %d values planted and found", len(values))
		}
		return detail, nil
	})
	return nil
}
