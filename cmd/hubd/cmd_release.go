package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/release"
)

// Exit codes of "hubd release"; the update helper of the host relies on them.
const (
	exitFailed    = 1 // a file cannot be read or written, and anything else
	exitUsage     = 2
	exitNoKey     = 3
	exitSignature = 4
	exitManifest  = 5
	exitBundle    = 6
	exitNotNewer  = 7
	exitTooOld    = 8
	exitFeed      = 9
)

var errUsage = errors.New(i18n.T("použití: hubd release keygen|sign|verify|check [volby]"))

func init() {
	commands["release"] = command{i18n.T("podpis a ověření vydání (bez přístupu k síti)"),
		func(_ context.Context, args []string) error {
			return releaseCommand(args, os.Stdin, os.Stdout, os.Stderr)
		}}
}

type codedError struct {
	error
	code int
}

func (e codedError) ExitCode() int { return e.code }
func (e codedError) Unwrap() error { return e.error }

func releaseCommand(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	err := runRelease(args, stdin, stdout, stderr)
	for _, known := range []struct {
		reason error
		code   int
	}{
		{errUsage, exitUsage},
		{release.ErrNoKey, exitNoKey},
		{release.ErrSignature, exitSignature},
		{release.ErrManifest, exitManifest},
		{release.ErrBundle, exitBundle},
		{release.ErrNotNewer, exitNotNewer},
		{release.ErrTooOld, exitTooOld},
		{release.ErrFeed, exitFeed},
	} {
		if errors.Is(err, known.reason) {
			return codedError{err, known.code}
		}
	}
	return err
}

func runRelease(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	fs := flag.NewFlagSet("release "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	parse := func(required ...string) error {
		if err := fs.Parse(args[1:]); err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		if fs.NArg() > 0 {
			return fmt.Errorf(i18n.T("%w: nadbytečný argument %q"), errUsage, fs.Arg(0))
		}
		for _, name := range required {
			if fs.Lookup(name).Value.String() == "" {
				return fmt.Errorf(i18n.T("%w: chybí --%s"), errUsage, name)
			}
		}
		return nil
	}

	switch args[0] {
	case "keygen":
		out := fs.String("out", "", i18n.T("nový soubor pro soukromý klíč"))
		if err := parse("out"); err != nil {
			return err
		}
		return releaseKeygen(*out, stdout)

	case "sign":
		bundle := fs.String("bundle", "", i18n.T("balíček family-ai-hub-VERZE.tar.gz"))
		keyFile := fs.String("key", "", i18n.T("soubor se soukromým klíčem"))
		keyEnv := fs.String("key-env", "", i18n.T("proměnná prostředí s cestou k souboru s klíčem"))
		keys := fs.String("keys", "", i18n.T("seznam důvěryhodných klíčů, ve kterém musí být i podepisující"))
		minFrom := fs.String("min-from", "", i18n.T("nejnižší verze, ze které lze aktualizovat (výchozí 1.0.0)"))
		notes := fs.String("notes-url", "", i18n.T("adresa popisu změn (https)"))
		if err := parse("bundle"); err != nil {
			return err
		}
		if (*keyFile == "") == (*keyEnv == "") {
			return fmt.Errorf(i18n.T("%w: zadejte právě jednu z voleb --key a --key-env"), errUsage)
		}
		if *keyEnv != "" {
			if *keyFile = os.Getenv(*keyEnv); *keyFile == "" {
				return fmt.Errorf(i18n.T("%w: proměnná %s je prázdná"), errUsage, *keyEnv)
			}
		}
		return releaseSign(*bundle, *keyFile, *keys, *minFrom, *notes, stdout, stderr)

	case "verify":
		manifest := fs.String("manifest", "", i18n.T("soubor manifestu"))
		signature := fs.String("signature", "", i18n.T("soubor podpisu"))
		bundle := fs.String("bundle", "", i18n.T("stažený balíček"))
		keys := fs.String("keys", "", i18n.T("seznam důvěryhodných klíčů z nainstalované verze"))
		installed := fs.String("installed", "", i18n.T("nainstalovaná verze"))
		if err := parse("manifest", "signature", "bundle", "keys", "installed"); err != nil {
			return err
		}
		if !release.ValidVersion(*installed) {
			return fmt.Errorf(i18n.T("%w: neplatná nainstalovaná verze"), errUsage)
		}
		version, err := releaseVerify(*manifest, *signature, *bundle, *keys, *installed)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, version)
		return err

	case "check":
		installed := fs.String("installed", "", i18n.T("nainstalovaná verze; doplní řádek newer=yes|no"))
		hosts := fs.String("hosts", strings.Join(release.DefaultHosts, ","), i18n.T("povolené servery, oddělené čárkou"))
		if err := parse(); err != nil {
			return err
		}
		if *installed != "" && !release.ValidVersion(*installed) {
			return fmt.Errorf(i18n.T("%w: neplatná nainstalovaná verze"), errUsage)
		}
		return releaseCheck(stdin, strings.Split(strings.ToLower(*hosts), ","), *installed, stdout)
	}
	return errUsage
}

func releaseKeygen(path string, stdout io.Writer) error {
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	encoded, err := release.MarshalPrivateKey(private)
	if err != nil {
		return err
	}
	// O_EXCL: an existing key is never overwritten.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf(i18n.T("soubor s klíčem nelze vytvořit: %w"), err)
	}
	_, err = f.Write(encoded)
	if err := errors.Join(err, f.Close()); err != nil {
		return fmt.Errorf(i18n.T("klíč nelze zapsat: %w"), err)
	}
	_, err = fmt.Fprintln(stdout, release.FormatPublicKey(public))
	return err
}

// readLimited returns at most limit+1 bytes, so that the caller's size check
// still sees that there was more.
func readLimited(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("soubor nelze otevřít: %w"), err)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf(i18n.T("soubor %s nelze přečíst: %w"), path, err)
	}
	return raw, nil
}

func readKeys(path string) ([]ed25519.PublicKey, error) {
	raw, err := readLimited(path, release.MaxKeys)
	if err != nil {
		return nil, err
	}
	return release.ParseKeys(raw)
}

func releaseSign(bundle, keyFile, keysFile, minFrom, notes string, stdout, stderr io.Writer) error {
	info, err := os.Stat(keyFile)
	if err != nil {
		return fmt.Errorf(i18n.T("soubor s klíčem nelze otevřít: %w"), err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return errors.New(i18n.T("soubor s klíčem smí číst jen vlastník (chmod 600)"))
	}
	raw, err := readLimited(keyFile, 4096)
	if err != nil {
		return err
	}
	key, err := release.ParsePrivateKey(raw)
	if err != nil {
		return err
	}
	if keysFile != "" {
		trusted, err := readKeys(keysFile)
		if err != nil {
			return err
		}
		public := key.Public().(ed25519.PublicKey)
		switch {
		case len(trusted) == 0:
			fmt.Fprintf(stderr, i18n.T("Varování: %s neobsahuje žádný klíč; toto vydání nepůjde aktualizovat ze zdroje vydání.\n"), keysFile)
		case !slices.ContainsFunc(trusted, func(k ed25519.PublicKey) bool { return k.Equal(public) }):
			return fmt.Errorf(i18n.T("%w: podepisující klíč není v seznamu %s"), release.ErrSignature, keysFile)
		}
	}
	m, err := release.Describe(bundle, minFrom, notes, time.Now())
	if err != nil {
		return err
	}
	manifest, err := m.Encode()
	if err != nil {
		return err
	}
	dir := filepath.Dir(bundle)
	for name, content := range map[string][]byte{
		release.ManifestName(m.Version):  manifest,
		release.SignatureName(m.Version): release.Sign(key, manifest),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			return fmt.Errorf(i18n.T("soubor nelze zapsat: %w"), err)
		}
	}
	_, err = fmt.Fprintln(stdout, m.Version)
	return err
}

func releaseVerify(manifestFile, signatureFile, bundle, keysFile, installed string) (string, error) {
	keys, err := readKeys(keysFile)
	if err != nil {
		return "", err
	}
	manifest, err := readLimited(manifestFile, release.MaxManifest)
	if err != nil {
		return "", err
	}
	signature, err := readLimited(signatureFile, release.MaxSignature)
	if err != nil {
		return "", err
	}
	m, err := release.Open(keys, manifest, signature)
	if err != nil {
		return "", err
	}
	if err := m.CheckUpdate(installed); err != nil {
		return "", err
	}
	if err := m.CheckBundle(bundle); err != nil {
		return "", err
	}
	return m.Version, nil
}

func releaseCheck(stdin io.Reader, hosts []string, installed string, stdout io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(stdin, release.MaxFeed+1))
	if err != nil {
		return fmt.Errorf(i18n.T("vstup nelze přečíst: %w"), err)
	}
	feed, err := release.ParseFeed(raw, hosts)
	if err != nil {
		return err
	}
	// One "key=value" per line; no value can hold a space, quote or line break.
	out := "version=" + feed.Version + "\n"
	if installed != "" {
		order, err := release.CompareVersions(feed.Version, installed)
		if err != nil {
			return err
		}
		newer := "no"
		if order > 0 {
			newer = "yes"
		}
		out += "newer=" + newer + "\n"
	}
	out += "notes_url=" + feed.NotesURL + "\n"
	for _, a := range []struct {
		key   string
		asset release.Asset
	}{{"bundle", feed.Bundle}, {"manifest", feed.Manifest}, {"signature", feed.Signature}} {
		out += a.key + "_name=" + a.asset.Name + "\n" + a.key + "_url=" + a.asset.URL + "\n"
	}
	_, err = io.WriteString(stdout, out)
	return err
}
