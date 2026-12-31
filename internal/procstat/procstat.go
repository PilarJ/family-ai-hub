// Package procstat reads the memory use of the current process. It is shared by
// the API and the worker so both report RSS the same way (A16).
package procstat

import (
	"os"
	"strconv"
	"strings"
)

// Memory returns the current and peak resident set size in bytes. ok is false
// where /proc is not available (macOS), so callers omit the metric instead of
// reporting zero.
func Memory() (rss, peak uint64, ok bool) {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return 0, 0, false
	}
	return parseStatus(string(raw))
}

func parseStatus(status string) (rss, peak uint64, ok bool) {
	for line := range strings.Lines(status) {
		name, value, _ := strings.Cut(line, ":")
		if name != "VmRSS" && name != "VmHWM" {
			continue
		}
		fields := strings.Fields(value) // "  1234 kB"
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		if name == "VmRSS" {
			rss = kb * 1024
		} else {
			peak = kb * 1024
		}
	}
	return rss, peak, rss > 0 && peak > 0
}
