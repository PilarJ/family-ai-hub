package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"familyhub/internal/i18n"
	"familyhub/internal/studio"
)

func init() {
	commands["studio"] = command{i18n.T("worker na Studiu: Claude Code a lokální model (studio [check] --config SOUBOR)"), runStudio}
}

func runStudio(ctx context.Context, args []string) error {
	check := len(args) > 0 && args[0] == "check"
	if check {
		args = args[1:]
	}
	fs := flag.NewFlagSet("studio", flag.ContinueOnError)
	path := fs.String("config", "", i18n.T("konfigurační soubor JSON"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" || fs.NArg() > 0 {
		return errors.New(i18n.T("použití: hubd studio [check] --config SOUBOR"))
	}
	cfg, err := studio.LoadConfig(*path)
	if err != nil {
		return err
	}
	if check {
		failed := 0
		for _, f := range studio.Check(ctx, cfg) {
			mark := "OK   "
			if !f.OK {
				mark = i18n.T("CHYBA")
				failed++
			}
			fmt.Printf("%s %s: %s\n", mark, f.Name, f.Detail)
		}
		if failed > 0 {
			return fmt.Errorf(i18n.T("kontrola našla problémů: %d"), failed)
		}
		return nil
	}
	s, err := studio.New(ctx, cfg)
	if err != nil {
		return err
	}
	return s.Run(ctx, Version)
}
