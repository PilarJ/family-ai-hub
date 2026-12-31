package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"strings"

	"familyhub/internal/backup"
	"familyhub/internal/config"
	"familyhub/internal/db"
	"familyhub/internal/i18n"
)

func init() {
	commands["backup"] = command{i18n.T("šifrovaná záloha: keygen, create, verify, restore"), runBackup}
}

var backupUsage = i18n.T("použití: hubd backup keygen|create|verify|restore [volby]")

func runBackup(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(backupUsage)
	}
	sub, args := args[0], args[1:]
	fs := flag.NewFlagSet("backup "+sub, flag.ContinueOnError)
	parse := func() error {
		if err := fs.Parse(args); err != nil {
			return err
		}
		if fs.NArg() > 0 {
			return fmt.Errorf(i18n.T("neznámý argument %q"), fs.Arg(0))
		}
		var missing []string
		fs.VisitAll(func(f *flag.Flag) {
			if strings.HasSuffix(f.Usage, i18n.T("(povinné)")) && f.Value.String() == "" {
				missing = append(missing, "--"+f.Name)
			}
		})
		if len(missing) > 0 {
			return fmt.Errorf(i18n.T("chybí volby: %s"), strings.Join(missing, ", "))
		}
		return nil
	}

	switch sub {
	case "apps-pack", "apps-verify", "apps-unpack", "apps-switch", "apps-discard":
		return runAppsBackup(sub, args)
	case "keygen":
		out := fs.String("out", "", i18n.T("soubor pro obnovovací klíč (povinné)"))
		if err := parse(); err != nil {
			return err
		}
		recipient, err := backup.Keygen(*out)
		if err != nil {
			return err
		}
		fmt.Println(recipient)
		fmt.Fprintln(os.Stderr, i18n.T("Obnovovací klíč uložte mimo tento počítač i mimo zálohy. Bez něj zálohu nelze obnovit."))
		return nil

	case "create":
		o := backup.CreateOptions{AppVersion: Version}
		fs.StringVar(&o.Recipient, "recipient", "", i18n.T("veřejný klíč age1... (povinné)"))
		fs.StringVar(&o.Out, "out", "", i18n.T("výstupní soubor .age (povinné)"))
		dbURL := fs.String("database-url", "", i18n.T("adresa databáze, jinak HUB_OWNER_DATABASE_URL"))
		fs.Func("include", i18n.T("přiložit soubor jako jméno=cesta, lze opakovat"), func(v string) error {
			name, path, ok := strings.Cut(v, "=")
			if !ok || name == "" || path == "" {
				return errors.New(i18n.T("očekává se jméno=cesta"))
			}
			o.Includes = append(o.Includes, backup.Include{Name: name, Path: path})
			return nil
		})
		if err := parse(); err != nil {
			return err
		}
		var err error
		if o.DatabaseURL, err = ownerURL(*dbURL); err != nil {
			return err
		}
		m, err := backup.Create(ctx, o)
		if err != nil {
			return err
		}
		return printJSON(m)

	case "verify", "restore":
		var o backup.RestoreOptions
		fs.StringVar(&o.Identity, "identity", "", i18n.T("soubor s obnovovacím klíčem (povinné)"))
		fs.StringVar(&o.In, "in", "", i18n.T("soubor zálohy (povinné)"))
		if sub == "restore" {
			fs.StringVar(&o.DatabaseURL, "database-url", "", i18n.T("prázdná cílová databáze, jinak HUB_OWNER_DATABASE_URL"))
			fs.StringVar(&o.FilesOut, "files-out", "", i18n.T("adresář pro přiložené soubory"))
		}
		if err := parse(); err != nil {
			return err
		}
		if sub == "verify" {
			m, err := backup.Verify(o.Identity, o.In)
			if err != nil {
				return err
			}
			return printJSON(m)
		}
		var err error
		if o.DatabaseURL, err = ownerURL(o.DatabaseURL); err != nil {
			return err
		}
		report, err := backup.Restore(ctx, o)
		if report != nil {
			if perr := printJSON(report); err == nil {
				err = perr
			}
		}
		return err
	}
	return errors.New(backupUsage)
}

// runAppsBackup handles the sibling archive with the data of local apps. Its
// directory argument holds one mounted volume per app, "<id>--<slug>".
func runAppsBackup(sub string, args []string) error {
	fs := flag.NewFlagSet("backup "+sub, flag.ContinueOnError)
	recipient := fs.String("recipient", "", i18n.T("veřejný klíč age1..."))
	out := fs.String("out", "", i18n.T("výstupní soubor .age"))
	identity := fs.String("identity", "", i18n.T("soubor s obnovovacím klíčem"))
	in := fs.String("in", "", i18n.T("soubor zálohy"))
	limit := fs.Int64("limit-mb", 0, i18n.T("data jedné aplikace nejvýš, 0 = bez omezení"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch {
	case sub == "apps-verify" && fs.NArg() == 0:
		names, err := backup.VolumeNames(*identity, *in)
		if err != nil {
			return err
		}
		for _, name := range names {
			fmt.Println(name)
		}
		missing, err := backup.VolumesMissing(*identity, *in)
		for _, m := range missing {
			_, slug, _ := strings.Cut(m.Volume, "--")
			fmt.Fprintf(os.Stderr, i18n.T("Pozor: data aplikace %s v této záloze nejsou, zůstanou současná.\n"), slug)
		}
		return err
	case sub == "apps-pack" && fs.NArg() == 1:
		skipped, err := backup.PackVolumes(*recipient, *out, fs.Arg(0), max(*limit, 0)<<20)
		for _, s := range skipped {
			fmt.Println(s.Volume, s.Why)
		}
		return err
	case sub == "apps-unpack" && fs.NArg() >= 1: // directory, then the volumes wanted
		return backup.UnpackVolumes(*identity, *in, fs.Arg(0), fs.Args()[1:]...)
	case sub == "apps-switch" && fs.NArg() == 1:
		return backup.SwitchVolumes(fs.Arg(0))
	case sub == "apps-discard" && fs.NArg() == 1:
		return backup.DiscardVolumes(fs.Arg(0))
	}
	return errors.New(backupUsage)
}

// ownerURL adds the password from the secret file unless the URL has one.
func ownerURL(flagValue string) (string, error) {
	var l config.Loader
	raw := flagValue
	if raw == "" {
		raw = l.Required("HUB_OWNER_DATABASE_URL")
	}
	password := l.String("HUB_OWNER_DB_PASSWORD", "")
	if err := l.Err(); err != nil {
		return "", err
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		if _, has := u.User.Password(); has {
			return raw, nil
		}
	}
	return db.WithPassword(raw, password), nil
}
