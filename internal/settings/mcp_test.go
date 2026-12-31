package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"familyhub/internal/domain"
)

func since(t *testing.T, d Dir) time.Time {
	t.Helper()
	_, at := readMCP(d.path(PartsFile))
	return at
}

// Every writer notes when the part went from not clearly on to on.
func TestMCPSinceIsWrittenWhenSwitchedOn(t *testing.T) {
	d := Dir(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(d), "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	save := func(on bool) time.Time {
		t.Helper()
		if err := d.SaveParts(domain.Parts{MCP: on}); err != nil {
			t.Fatal(err)
		}
		return since(t, d)
	}
	start := time.Now()
	put(t, d, PartsFile, `{"mcp":false}`) // nothing else chosen
	first := save(true)
	if first.Before(start) || !save(true).Equal(first) {
		t.Error("web", first, since(t, d))
	}
	if !save(false).IsZero() || !save(true).After(first) {
		t.Error("web off and on", since(t, d))
	}
	// The same through ./hub.
	term := func(on bool) time.Time {
		t.Helper()
		raw, err := os.ReadFile(d.path(PartsFile))
		if err != nil {
			t.Fatal(err)
		}
		put(t, d, PartsFile, string(WithMCP(raw, on)))
		return since(t, d)
	}
	before := since(t, d)
	if !term(true).Equal(before) || !term(false).IsZero() || !term(true).After(before) {
		t.Error("terminal", before, since(t, d))
	}
	var p domain.Parts
	raw, _ := os.ReadFile(d.path(PartsFile))
	if err := json.Unmarshal(raw, &p); err != nil || !p.MCP {
		t.Error(string(raw), err)
	}
}

// What cannot be told counts as switched on just now.
func TestMCPSwitchFailsTowardsCancelled(t *testing.T) {
	d := Dir(t.TempDir())
	s := NewMCPSwitch(d)
	old := time.Now().Add(-time.Hour).UTC()
	record := `{"mcp":true,"mcp_since":"` + old.Format(time.RFC3339Nano) + `"}`
	put(t, d, PartsFile, record)
	if on, at := s.Read(); !on || !at.Equal(old) {
		t.Error("recorded", on, at)
	}
	// Unreadable in between: the old time no longer says anything.
	put(t, d, PartsFile, "{")
	if on, _ := s.Read(); on {
		t.Error("on")
	}
	put(t, d, PartsFile, record)
	start := time.Now()
	on, at := s.Read()
	if !on || at.Before(start) {
		t.Error("after unreadable", on, at)
	}
	if _, again := s.Read(); !again.Equal(at) {
		t.Error("moves", at, again)
	}
	for _, without := range []string{`{"mcp":true}`, `{"mcp":true,"mcp_since":"yesterday"}`} {
		put(t, d, PartsFile, without)
		s := NewMCPSwitch(d)
		start := time.Now()
		_, at := s.Read()
		if _, again := s.Read(); at.Before(start) || !again.Equal(at) {
			t.Error(without, at, again)
		}
	}
}
