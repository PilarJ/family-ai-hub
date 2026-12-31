package main

// One place where every secret and private text of a run is noted when it comes
// into being, so that A11 looks for all of them. The shell adds its own to the
// same file.

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"unicode/utf8"
)

var registryMu sync.Mutex

// minPrivate keeps short common phrases out: they would be found in ordinary
// program messages.
const minPrivate = 12

func record(values ...string) {
	path := os.Getenv("HUBTEST_REGISTRY")
	if path == "" || len(values) == 0 {
		return
	}
	appendLines(path, values...)
}

func appendLines(path string, values ...string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.WriteString(strings.Join(values, "\n") + "\n")
		f.Close()
	}
	if err != nil {
		// A value the scan does not know about would let it pass wrongly.
		fmt.Fprintln(os.Stderr, "the registry of test values cannot be written:", err)
		os.Exit(1)
	}
}

// secretValue registers a password or token and returns it.
func secretValue(v string) string {
	if v != "" {
		record(v)
	}
	return v
}

// sessionValue registers a session cookie or an OAuth token. The client is
// given it, so it is in the answers by design; in logs and audit it must not be.
// HUBTEST_ISSUED names the list of these, for a search of those two.
func sessionValue(v string) string {
	if path := os.Getenv("HUBTEST_ISSUED"); path != "" && v != "" {
		appendLines(path, v)
	}
	return secretValue(v)
}

// privateText registers the lines of a text the Hub must keep to its readers.
func privateText(v string) {
	for line := range strings.Lines(v) {
		if line = strings.TrimSpace(line); utf8.RuneCountInString(line) >= minPrivate {
			record(line)
		}
	}
}

// registerPrivate looks at a request body or tool arguments before they leave.
func registerPrivate(body any) {
	m, ok := body.(map[string]any)
	if !ok {
		return
	}
	for _, key := range []string{"text", "instruction"} {
		if v, ok := m[key].(string); ok {
			privateText(v)
		}
	}
	for _, key := range []string{"password"} {
		if v, ok := m[key].(string); ok {
			secretValue(v)
		}
	}
}
