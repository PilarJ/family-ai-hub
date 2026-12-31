package studio

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const sandboxExec = "/usr/bin/sandbox-exec"

// sandboxProfile is applied to the test command, because it executes code the
// model has just written: no network, writes only inside the run directory, no
// reading of home directories or volumes except what is listed. It is one layer
// of protection, not a virtual machine.
func sandboxProfile(w *workspace, readPaths, secretFiles []string) string {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return strconv.Quote(p)
	}
	subpaths := func(paths ...string) string {
		var b strings.Builder
		for _, p := range paths {
			b.WriteString(" (subpath " + real(p) + ")")
		}
		return b.String()
	}
	hidden := []string{"/Users", "/Volumes", "/private/tmp", "/Library/Keychains"}
	if home, err := os.UserHomeDir(); err == nil {
		hidden = append(hidden, home)
	}
	lines := []string{
		"(version 1)",
		"(allow default)",
		"(deny network*)",
		// The run may only signal its own processes.
		"(deny signal)",
		"(allow signal (target same-sandbox))",
		// No way to ask another, unconfined process to do the work.
		"(deny lsopen)",
		"(deny appleevent-send)",
		"(deny job-creation)",
		`(deny mach-lookup (global-name "com.apple.SecurityServer") (global-name "com.apple.securityd.xpc") (global-name "com.apple.pasteboard.1"))`,
		"(deny file-write*)",
		`(allow file-write*` + subpaths(w.tree, w.scratch) + ` (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper") (subpath "/dev/fd"))`,
		"(deny file-read*" + subpaths(hidden...) + ")",
		"(allow file-read-metadata)",
		"(allow file-read*" + subpaths(append([]string{w.tree, w.scratch}, readPaths...)...) + ")",
	}
	for _, f := range secretFiles {
		lines = append(lines, "(deny file-read* (literal "+real(f)+"))")
	}
	return strings.Join(lines, "\n") + "\n"
}
