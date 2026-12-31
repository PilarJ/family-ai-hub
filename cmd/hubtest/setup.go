package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// cmdSetup writes the environment file of the other commands. It reads lines
// from stdin so that no secret appears in a process list:
//
//	base URL
//	account ROLE NAME
//	invite ROLE URL      (accepts the invite and sets a random password)
//	pat ROLE TOKEN
//	node NAME TOKEN
//
// An existing file is extended.
func cmdSetup(r *reporter, args []string) error {
	fl := flag.NewFlagSet("setup", flag.ContinueOnError)
	out := fl.String("env", "", "environment file")
	if err := fl.Parse(args); err != nil {
		return err
	}
	env := &Env{}
	if _, err := os.Stat(*out); err == nil {
		if env, err = loadEnv(*out); err != nil {
			return err
		}
	}
	if env.Accounts == nil {
		env.Accounts = map[string]Account{}
	}
	if env.Nodes == nil {
		env.Nodes = map[string]string{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		f := strings.Fields(in.Text())
		switch {
		case len(f) == 0:
		case len(f) == 2 && f[0] == "base":
			env.BaseURL = f[1]
		case len(f) == 3 && f[0] == "account":
			a := env.Accounts[f[1]]
			a.Name = f[2]
			env.Accounts[f[1]] = a
		case len(f) == 3 && f[0] == "pat":
			a := env.Accounts[f[1]]
			a.PAT = f[2]
			env.Accounts[f[1]] = a
		case len(f) == 3 && f[0] == "node":
			env.Nodes[f[1]] = f[2]
		case len(f) == 3 && f[0] == "invite":
			a := env.Accounts[f[1]]
			a.Password = secretValue("T-" + randomURL(18))
			if err := acceptInvite(ctx, env.BaseURL, f[2], a.Password); err != nil {
				return fmt.Errorf("invitation of account %s: %w", f[1], err)
			}
			env.Accounts[f[1]] = a
		default:
			return errors.New("unknown setup line " + f[0])
		}
	}
	if err := in.Err(); err != nil {
		return err
	}
	return writeJSONFile(*out, env)
}

func acceptInvite(ctx context.Context, base, inviteURL, password string) error {
	b, err := newBrowser(base, nil)
	if err != nil {
		return err
	}
	p, err := b.get(ctx, inviteURL)
	if err != nil {
		return errors.New("the invitation page cannot be loaded")
	}
	for _, f := range parseForms(p.Body) {
		if _, ok := f.Types["password2"]; !ok {
			continue
		}
		f.Values.Set("password", password)
		f.Values.Set("password2", password)
		res, err := b.submit(ctx, p, f, first(f.Buttons))
		if err != nil {
			return errors.New("submitting the invitation failed")
		}
		if res.Status != 200 {
			return fmt.Errorf("setting the password: status %d", res.Status)
		}
		return nil
	}
	return fmt.Errorf("the invitation form is missing (status %d)", p.Status)
}

// cmdLogin proves that the passwords set earlier still sign in (A10, A15).
func cmdLogin(r *reporter, args []string) error {
	var id, only, name *string
	env, err := commonFlags("login", args, func(f *flag.FlagSet) {
		id = f.String("id", "A10", "ID testu")
		only = f.String("role", "", "this account only")
		name = f.String("name", "sign-in with the original password", "name of the test")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	r.check(*id, *name, func() (string, error) {
		n := 0
		for role, a := range env.Accounts {
			if a.Password == "" || (*only != "" && role != *only) {
				continue
			}
			if _, err := webSession(ctx, env.BaseURL, a); err != nil {
				return "", fmt.Errorf("account %s: %w", role, err)
			}
			n++
		}
		if n == 0 {
			return "", errors.New("no account with a password")
		}
		return fmt.Sprintf("%d accounts", n), nil
	})
	return nil
}
