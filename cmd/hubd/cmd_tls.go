package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/tlsgen"
)

func init() {
	commands["tls"] = command{i18n.T("vytvoří místní CA a certifikát serveru"), runTLS}
}

func runTLS(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("tls", flag.ContinueOnError)
	out := fs.String("out", "", i18n.T("adresář pro certifikáty"))
	hosts := fs.String("hosts", "", i18n.T("jména a IP adresy serveru oddělené čárkou"))
	check := fs.Bool("check", false, i18n.T("jen ověří, že --cert a --key lze načíst a patří k sobě"))
	cert := fs.String("cert", "", i18n.T("certifikát pro --check"))
	key := fs.String("key", "", i18n.T("soukromý klíč pro --check"))
	state := fs.String("state", "", i18n.T("vypíše stav platnosti certifikátu v souboru: ok, expiring, expired"))
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *state != "" {
		s, err := tlsgen.State(*state, time.Now())
		if err != nil {
			return err
		}
		fmt.Println(s)
		return nil
	}
	if *check {
		if _, err := tls.LoadX509KeyPair(*cert, *key); err != nil {
			return fmt.Errorf(i18n.T("certifikát a soukromý klíč nelze použít: %w"), err)
		}
		return nil
	}
	if *out == "" {
		return errors.New(i18n.T("chybí --out"))
	}
	var list []string
	for _, h := range strings.Split(*hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			list = append(list, h)
		}
	}
	if err := tlsgen.Generate(*out, list, time.Now()); err != nil {
		return err
	}
	fmt.Printf(i18n.T("Certifikát vytvořen. Klientům přidejte mezi důvěryhodné soubor %s; %s nesdílejte.\n"),
		tlsgen.CACertFile, tlsgen.CAKeyFile)
	return nil
}
