// Package config reads settings from HUB_* environment variables. Every
// variable X also accepts X_FILE pointing to a mounted secret file.
package config

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/safefile"
)

// Get returns HUB variable name (without prefix handling), or def.
func Get(name, def string) (string, error) {
	if path := os.Getenv(name + "_FILE"); path != "" {
		raw, err := read(path)
		if err != nil {
			return "", fmt.Errorf("%s_FILE: %w", name, err)
		}
		return strings.TrimSpace(string(raw)), nil
	}
	if v := os.Getenv(name); v != "" {
		return v, nil
	}
	return def, nil
}

func read(path string) ([]byte, error) {
	f, err := safefile.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// Loader collects all problems so the operator sees them at once.
type Loader struct{ problems []string }

func (l *Loader) String(name, def string) string {
	v, err := Get(name, def)
	if err != nil {
		l.problems = append(l.problems, err.Error())
	}
	return v
}

func (l *Loader) Required(name string) string {
	v := l.String(name, "")
	if v == "" {
		l.problems = append(l.problems, name+i18n.T(" není nastaveno"))
	}
	return v
}

func (l *Loader) Bool(name string, def bool) bool {
	v := l.String(name, strconv.FormatBool(def))
	b, err := strconv.ParseBool(v)
	if err != nil {
		l.problems = append(l.problems, name+i18n.T(" musí být true nebo false"))
	}
	return b
}

func (l *Loader) Int(name string, def int) int {
	v := l.String(name, strconv.Itoa(def))
	n, err := strconv.Atoi(v)
	if err != nil {
		l.problems = append(l.problems, name+i18n.T(" musí být celé číslo"))
	}
	return n
}

func (l *Loader) Duration(name string, def time.Duration) time.Duration {
	v := l.String(name, def.String())
	d, err := time.ParseDuration(v)
	if err != nil {
		l.problems = append(l.problems, name+i18n.T(" musí být doba, například 30s"))
	}
	return d
}

func (l *Loader) List(name string) []string {
	var out []string
	for _, p := range strings.Split(l.String(name, ""), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func (l *Loader) Err() error {
	if len(l.problems) == 0 {
		return nil
	}
	return fmt.Errorf(i18n.T("konfigurace: %s"), strings.Join(l.problems, "; "))
}
