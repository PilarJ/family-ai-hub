// Package i18n gives the texts of the Hub in the language of the installation.
// The source language is Czech and a text is its own key; en/*.json hold the
// English ones. HUB_LANG is read once, when the program starts, so variables of
// packages may hold translated texts too. An unknown text stays Czech.
package i18n

import (
	"embed"
	"encoding/json"
	"os"
	"strings"
)

//go:embed en/*.json
var files embed.FS

// English tells whether the Hub speaks English; Czech is the default, so an
// installation from before the choice keeps its language.
var English = os.Getenv("HUB_LANG") == "en"

var english = load()

func load() map[string]string {
	if !English {
		return nil
	}
	all, err := read()
	if err != nil {
		panic(err) // embedded, so found by the tests
	}
	return all
}

func read() (map[string]string, error) {
	all := map[string]string{}
	entries, err := files.ReadDir("en")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		raw, err := files.ReadFile("en/" + e.Name())
		if err != nil {
			return nil, err
		}
		one := map[string]string{}
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, err
		}
		for k, v := range one {
			all[k] = v
		}
	}
	return all, nil
}

// T returns text in the language of the installation.
func T(text string) string {
	if v := english[text]; v != "" {
		return v
	}
	return text
}

// Decimal writes a number formatted with a decimal point the way the language
// does: Czech has a comma.
func Decimal(number string) string {
	if English {
		return number
	}
	return strings.Replace(number, ".", ",", 1)
}

// Lines translates a template or script line by line; indentation is kept.
func Lines(source string) string {
	if !English {
		return source
	}
	lines := strings.Split(source, "\n")
	for i, line := range lines {
		key := strings.TrimSpace(line)
		if v := english[key]; v != "" && key != "" {
			lines[i] = strings.Replace(line, key, v, 1)
		}
	}
	return strings.Join(lines, "\n")
}
