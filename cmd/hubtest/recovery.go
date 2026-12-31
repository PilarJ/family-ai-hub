package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// recoveryState is what the in-place restore check carries from before the
// backup to after the restore. The file holds secrets and stays in the work dir.
type recoveryState struct {
	ClientID, Access, Refresh string
	OldPassword               string
	NoteID                    string
}

// cmdInPlace proves that a restore into the same installation does not bring
// back what was revoked after the backup. The shell takes the backup, revokes
// and restores between the steps: before, after-backup, check.
//
// Accounts in the environment file: adam (control), gone (connections revoked
// after the backup), off (disabled after it), reset (recovered after it).
func cmdInPlace(r *reporter, args []string) error {
	var step, stateFile *string
	env, err := commonFlags("inplace", args, func(f *flag.FlagSet) {
		step = f.String("step", "", "before, after-backup or check")
		stateFile = f.String("state", "", "state file")
	})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	adam, err := env.client("adam")
	if err != nil {
		return err
	}
	switch *step {
	case "before":
		var st recoveryState
		r.check("A10", "before the backup the tokens and passwords of all test accounts work", func() (string, error) {
			set, err := oauthLogin(ctx, env.BaseURL, nil, env.Accounts["gone"], "hubtest-obnova-"+randomURL(6))
			if err != nil {
				return "", err
			}
			st = recoveryState{ClientID: set.ClientID, Access: set.Access, Refresh: set.Refresh, OldPassword: env.Accounts["reset"].Password}
			for _, token := range []string{env.Accounts["gone"].PAT, set.Access, env.Accounts["off"].PAT} {
				if _, err := (&api{base: env.BaseURL, token: token}).call(ctx, "GET", "/v1/me", nil, nil); err != nil {
					return "", err
				}
			}
			for _, role := range []string{"off", "reset"} {
				if _, err := webSession(ctx, env.BaseURL, env.Accounts[role]); err != nil {
					return "", fmt.Errorf("account %s: %w", role, err)
				}
			}
			m, err := saveMemory(ctx, adam, map[string]any{"space": "family", "text": "Kontrolní poznámka před zálohou k obnově"})
			st.NoteID = m.ID
			return "", err
		})
		return writeJSONFile(*stateFile, st)
	case "after-backup":
		var st recoveryState
		if err := readJSON(*stateFile, &st); err != nil {
			return err
		}
		r.check("A10", "after the backup the revoked access really does not work and the note is deleted", func() (string, error) {
			for _, token := range []string{env.Accounts["gone"].PAT, st.Access, env.Accounts["off"].PAT} {
				if _, err := (&api{base: env.BaseURL, token: token}).call(ctx, "GET", "/v1/me", nil, nil, 401); err != nil {
					return "", err
				}
			}
			// Only a browser may delete a record.
			web, err := webSession(ctx, env.BaseURL, env.Accounts["adam"])
			if err != nil {
				return "", err
			}
			p, f, err := web.openForm(ctx, "/memories/"+st.NoteID+"/delete", "/delete", nil)
			if err != nil {
				return "", err
			}
			if _, err := web.submit(ctx, p, f, first(f.Buttons)); err != nil {
				return "", err
			}
			_, err = adam.call(ctx, "GET", "/v1/memories/"+st.NoteID, nil, nil, 404)
			return "", err
		})
	case "check":
		var st recoveryState
		if err := readJSON(*stateFile, &st); err != nil {
			return err
		}
		r.check("A10", "after restoring in the same installation the deleted note is back and the valid token works", func() (string, error) {
			if _, err := adam.call(ctx, "GET", "/v1/memories/"+st.NoteID, nil, nil); err != nil {
				return "", err
			}
			_, err := adam.call(ctx, "GET", "/v1/me", nil, nil)
			return "", err
		})
		r.check("A10", "a restore does not bring back a revoked personal token or OAuth connection", func() (string, error) {
			for _, token := range []string{env.Accounts["gone"].PAT, st.Access} {
				if _, err := (&api{base: env.BaseURL, token: token}).call(ctx, "GET", "/v1/me", nil, nil, 401); err != nil {
					return "", err
				}
			}
			status, err := refreshStatus(ctx, env.BaseURL, st)
			if err != nil {
				return "", err
			}
			if status != http.StatusBadRequest && status != http.StatusUnauthorized {
				return "", fmt.Errorf("refresh token: status %d", status)
			}
			return "", nil
		})
		r.check("A10", "a restore does not enable an account disabled after the backup", func() (string, error) {
			if _, err := (&api{base: env.BaseURL, token: env.Accounts["off"].PAT}).call(ctx, "GET", "/v1/me", nil, nil, 401); err != nil {
				return "", err
			}
			return "", refusedLogin(ctx, env.BaseURL, env.Accounts["off"])
		})
		r.check("A10", "for an account restored by invitation the new password works, not the old one", func() (string, error) {
			a := env.Accounts["reset"]
			if a.Password == st.OldPassword {
				return "", errors.New("the account did not get a new password")
			}
			old := a
			old.Password = st.OldPassword
			if err := refusedLogin(ctx, env.BaseURL, old); err != nil {
				return "", fmt.Errorf("old password: %w", err)
			}
			_, err := webSession(ctx, env.BaseURL, a)
			return "", err
		})
	default:
		return errors.New("unknown step " + *step)
	}
	return nil
}

// refusedLogin succeeds only when the password was actually rejected: a rate
// limited attempt says nothing and is retried.
func refusedLogin(ctx context.Context, base string, a Account) error {
	for attempt := 0; ; attempt++ {
		b, err := newBrowser(base, nil)
		if err != nil {
			return err
		}
		_, err = b.login(ctx, a)
		switch {
		case err == nil:
			return errors.New("sign-in went through")
		case strings.Contains(err.Error(), "status 401"):
			return nil
		case attempt >= 4 || !strings.Contains(err.Error(), "status 429"):
			return err
		}
		time.Sleep(8 * time.Second)
	}
}

func refreshStatus(ctx context.Context, base string, st recoveryState) (int, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {st.Refresh}, "client_id": {st.ClientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/oauth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, errors.New("refresh token exchange: connection failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// publicLockout guesses a password ten times over the public listener. The
// correct one must then be refused there, or nothing was locked and the later
// private sign-in would prove nothing.
func publicLockout(ctx context.Context, base string, rt http.RoundTripper, a Account) (string, error) {
	attempt := func(password string) (int, error) {
		b, err := newBrowser(base, rt)
		if err != nil {
			return 0, err
		}
		p, err := b.get(ctx, "/oauth/login?return_to=%2F")
		if err != nil {
			return 0, err
		}
		try := a
		try.Password = password
		f, ok := loginForm(p, try)
		if !ok {
			return 0, fmt.Errorf("the public sign-in form is missing (status %d)", p.Status)
		}
		res, err := b.submit(ctx, p, f, first(f.Buttons))
		if err != nil {
			return 0, err
		}
		return res.Status, nil
	}
	for i := range 10 {
		status, err := attempt("spatne-heslo-" + randomURL(9))
		if err != nil {
			return "", err
		}
		if status != http.StatusUnauthorized && status != http.StatusTooManyRequests {
			return "", fmt.Errorf("attempt %d with a wrong password: status %d", i+1, status)
		}
	}
	// Longer than one refill of the per-address limit, so that what still
	// refuses is the lock of the account.
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-time.After(7 * time.Second):
	}
	status, err := attempt(a.Password)
	if err != nil {
		return "", err
	}
	if status != http.StatusTooManyRequests {
		return "", fmt.Errorf("correct password after 10 wrong ones: status %d, expected 429", status)
	}
	return "", nil
}
