package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"familyhub/internal/calendar/calsync"
	"familyhub/internal/core"
	"familyhub/internal/i18n"

	"github.com/jackc/pgx/v5"
)

func init() {
	commands["files"] = command{i18n.T("check: ověří, že klíč k souborům otevře uložené soubory"), runFiles}
}

var filesUsage = i18n.T("použití: hubd files check --key-file SOUBOR [--database-url ADRESA]")

// runFiles is what ./hub asks before it confirms a restore.
func runFiles(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "check" {
		return errors.New(filesUsage)
	}
	flags := flag.NewFlagSet("files check", flag.ContinueOnError)
	keyFile := flags.String("key-file", "", i18n.T("soubor s klíčem k souborům"))
	dbURL := flags.String("database-url", "", i18n.T("adresa databáze, jinak HUB_OWNER_DATABASE_URL"))
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() > 0 || *keyFile == "" {
		return errors.New(filesUsage)
	}
	// A missing or unreadable key matters only when there are files.
	var key []byte
	raw, err := os.ReadFile(*keyFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return errors.New(i18n.T("klíč k souborům nelze přečíst"))
	}
	if key, err = base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw))); err != nil {
		key = nil
	}
	url, err := ownerURL(*dbURL)
	if err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return errors.New(i18n.T("databáze nedostupná")) // the original error may contain the password
	}
	defer conn.Close(context.WithoutCancel(ctx))
	n, err := core.CheckFiles(ctx, conn, key)
	if err == nil {
		err = calsync.CheckSecrets(ctx, conn, key)
	}
	if err != nil {
		return err
	}
	fmt.Println(i18n.T("soubory:"), n)
	return nil
}
