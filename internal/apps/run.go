package apps

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"familyhub/internal/i18n"
)

// The entry points below run inside the app's container, on files of the
// installed package, which are untrusted.

var errNoEntry = errors.New(i18n.T("balíček neurčuje, který program spustit"))

func readSmall(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, maxFileBytes))
}

// NPMEntry finds the script of an installed package: its only "bin", or the one
// named like the package.
func NPMEntry(root, name string) (string, error) {
	dir := filepath.Join(root, "node_modules", filepath.FromSlash(name))
	raw, err := readSmall(filepath.Join(dir, "package.json"))
	if err != nil {
		return "", err
	}
	var manifest struct{ Bin json.RawMessage }
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", err
	}
	var one string
	if json.Unmarshal(manifest.Bin, &one) != nil {
		var many map[string]string
		if err := json.Unmarshal(manifest.Bin, &many); err != nil {
			return "", errNoEntry
		}
		one = many[name[strings.LastIndexByte(name, '/')+1:]]
		if one == "" && len(many) == 1 {
			for _, v := range many {
				one = v
			}
		}
	}
	if one == "" || !plain(one) || !filepath.IsLocal(filepath.Clean(one)) {
		return "", errNoEntry
	}
	return filepath.Join(dir, one), nil
}

var separators = regexp.MustCompile(`[-_.]+`)

func normalName(name string) string { return strings.ToLower(separators.ReplaceAllString(name, "-")) }

var scriptName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// PyPIEntry finds the console script of an installed distribution.
func PyPIEntry(root, name string) (string, error) {
	found, err := filepath.Glob(filepath.Join(root, "*.dist-info"))
	if err != nil {
		return "", err
	}
	for _, info := range found {
		dist, _, _ := strings.Cut(strings.TrimSuffix(filepath.Base(info), ".dist-info"), "-")
		if normalName(dist) != normalName(name) {
			continue
		}
		raw, err := readSmall(filepath.Join(info, "entry_points.txt"))
		if err != nil {
			return "", errNoEntry
		}
		var scripts []string
		section := ""
		for line := range strings.Lines(string(raw)) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				section = line
				continue
			}
			script, _, ok := strings.Cut(line, "=")
			script = strings.TrimSpace(script)
			if ok && section == "[console_scripts]" && scriptName.MatchString(script) {
				if normalName(script) == normalName(name) {
					return filepath.Join(root, "bin", script), nil
				}
				scripts = append(scripts, script)
			}
		}
		if len(scripts) == 1 {
			return filepath.Join(root, "bin", scripts[0]), nil
		}
	}
	return "", errNoEntry
}
