package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"familyhub/internal/domain"
)

// The part "mcp" has one record, shared/parts.json. The api, the planner of
// local apps and ./hub read it with this code, so that they never disagree:
// anything but an ordinary readable file with a clear yes is off. Beside the
// yes it says since when: an order made before that is not confirmed any more,
// however the switching off and on went.

const sinceKey = "mcp_since"

// MCPOn reads the record at file.
func MCPOn(file string) bool {
	on, _ := readMCP(file)
	return on
}

// readMCP returns the choice and since when; zero when off or not recorded.
func readMCP(file string) (on bool, since time.Time) {
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return false, time.Time{}
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Nlink != 1 {
		return false, time.Time{}
	}
	raw, err := Dir(filepath.Dir(file)).hostFile(filepath.Base(file))
	if err != nil || !MCPOnData(raw) {
		return false, time.Time{}
	}
	return true, sinceOf(raw)
}

func sinceOf(raw []byte) time.Time {
	var r struct {
		Since time.Time `json:"mcp_since"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return time.Time{}
	}
	return r.Since
}

// MCPOnData is MCPOn of the record's content.
func MCPOnData(raw []byte) bool {
	var p domain.Parts
	return len(raw) <= maxHostBytes && json.Unmarshal(raw, &p) == nil && p.MCP
}

// MCPOn reads the owner's choice of the part "mcp".
func (d Dir) MCPOn() bool { return MCPOn(d.path(PartsFile)) }

// switchedSince is the time to record with mcp set to on, given the record so
// far: kept while the part stays on, else now.
func switchedSince(before []byte) time.Time {
	if at := sinceOf(before); MCPOnData(before) && !at.IsZero() {
		return at
	}
	return time.Now().UTC()
}

// WithMCP returns the record with the part "mcp" set and the rest as it was.
func WithMCP(raw []byte, on bool) []byte {
	record := map[string]any{}
	if json.Unmarshal(raw, &record) != nil || record == nil {
		record = map[string]any{}
	}
	record["mcp"] = on
	delete(record, sinceKey)
	if on {
		record[sinceKey] = switchedSince(raw)
	}
	out, _ := json.MarshalIndent(record, "", "  ") // of what was just parsed
	return append(out, '\n')
}

// MCPSwitch is the api's reading of the record. What it cannot tell, a missing
// time or a record it saw unreadable or off in between, counts as switched on
// at this reading: towards cancelled.
type MCPSwitch struct {
	file  string
	mu    sync.Mutex
	off   bool      // seen since the last time it was on
	floor time.Time // no earlier than this
}

// NewMCPSwitch reads the record of d.
func NewMCPSwitch(d Dir) *MCPSwitch { return &MCPSwitch{file: d.path(PartsFile)} }

// Read returns whether the part is on and since when.
func (s *MCPSwitch) Read() (on bool, since time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	on, since = readMCP(s.file)
	if !on {
		s.off = true
		return false, time.Time{}
	}
	if s.off || since.IsZero() && s.floor.IsZero() {
		s.off, s.floor = false, time.Now()
	}
	if s.floor.After(since) {
		since = s.floor
	}
	return true, since
}
