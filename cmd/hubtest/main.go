// Command hubtest is the black-box acceptance and load client of the Family AI
// Hub. It talks to a running installation over REST, MCP and the HTML forms.
package main

import (
	"fmt"
	"os"
	"slices"
)

// commands maps a subcommand to its implementation. An error means the command
// could not run at all; failed assertions are reported as result lines.
var commands = map[string]func(*reporter, []string) error{
	"scan":      cmdScan,
	"needles":   cmdNeedles,
	"seed":      cmdSeed,
	"load":      cmdLoad,
	"reconcile": cmdReconcile,
	"setup":     cmdSetup,
	"login":     cmdLogin,
	"inplace":   cmdInPlace,
	"identity":  cmdIdentity,
	"persist":   cmdPersist,
	"snapshot":  cmdSnapshot,
	"fixtures":  cmdFixtures,
	"approval":  cmdApproval,
	"race":      cmdRace,
	"a13":       cmdA13,
	"fakeha":    cmdFakeHA,
	"offline":   cmdOffline,
	"code":      cmdCode,
	"work":      cmdWork,
	"public":    cmdPublic,
	"live":      cmdLive,
	"rss":       cmdRSS,
	"report":    cmdReport,
	"webadmin":  cmdWebAdmin,
	"webaccess": cmdWebAccess,
	"webpublic": cmdWebPublic,
	"typing":    cmdTyping,
	"webupdate": cmdWebUpdate,
}

func main() {
	if len(os.Args) < 2 || commands[os.Args[1]] == nil {
		names := make([]string, 0, len(commands))
		for n := range commands {
			names = append(names, n)
		}
		slices.Sort(names)
		fmt.Fprintln(os.Stderr, "Usage: hubtest <command> [options]; commands:", names)
		os.Exit(2)
	}
	r := newReporter()
	if err := commands[os.Args[1]](r, os.Args[2:]); err != nil {
		r.emit(Result{ID: "setup", Name: os.Args[1], Status: "fail", Detail: err.Error()})
	}
	if r.failed > 0 {
		os.Exit(1)
	}
}
