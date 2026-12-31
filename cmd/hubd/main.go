// Command hubd is the single binary of the Family AI Hub. Each mode runs as a
// separate process with its own credentials.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"familyhub/internal/i18n"
)

// Version is set by -ldflags "-X main.Version=...".
var Version = "dev"

type command struct {
	summary string
	run     func(ctx context.Context, args []string) error
}

// commands is filled by init functions in cmd_*.go.
var commands = map[string]command{}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if len(os.Args) < 2 || commands[os.Args[1]].run == nil {
		usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := commands[os.Args[1]].run(ctx, os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, i18n.T("Chyba:"), err)
		os.Exit(exitCode(err))
	}
}

// exitCode is 1, unless the error of a command names another one.
func exitCode(err error) int {
	var coded interface{ ExitCode() int }
	switch {
	case err == nil:
		return 0
	case errors.As(err, &coded):
		return coded.ExitCode()
	}
	return 1
}

func usage() {
	fmt.Fprintln(os.Stderr, "hubd", Version, i18n.T("\n\nPoužití: hubd <příkaz> [volby]"))
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, n := range names {
		fmt.Fprintf(os.Stderr, "  %-14s %s\n", n, commands[n].summary)
	}
}
