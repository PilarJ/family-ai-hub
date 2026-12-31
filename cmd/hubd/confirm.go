package main

// Remote access is switched on from the web only after the running public
// service has said that it serves the address. api and public share no network:
// api leaves a candidate with a random nonce in the settings, public builds and
// checks its handler for it and answers with the nonce in a volume api only
// reads.

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"time"

	"familyhub/internal/i18n"
	"familyhub/internal/safefile"
	"familyhub/internal/settings"
)

const (
	// candidateTTL is how long a candidate left behind is still looked at.
	candidateTTL = time.Minute
	confirmPoll  = 200 * time.Millisecond
)

// publicConfirmWait is a variable only so that tests need not wait.
var publicConfirmWait = 15 * time.Second

type publicAnswer struct {
	Nonce string `json:"nonce"`
	OK    bool   `json:"ok"`
}

func readAnswer(path string) (a publicAnswer) {
	f, err := safefile.Open(path)
	if err != nil {
		return a
	}
	defer f.Close()
	if json.NewDecoder(io.LimitReader(f, 4<<10)).Decode(&a) != nil {
		return publicAnswer{}
	}
	return a
}

// confirmPublic is the question of the private web. Its errors are shown to the
// owner, so they carry nothing of what the public service wrote.
func confirmPublic(dir settings.Dir, statusFile string) func(context.Context, string) error {
	var one sync.Mutex // one candidate at a time
	silent := errors.New(i18n.T("veřejná služba neodpověděla, zkontrolujte, že běží (./hub status)"))
	return func(ctx context.Context, publicURL string) error {
		if statusFile == "" {
			return silent
		}
		one.Lock()
		defer one.Unlock()
		c := settings.Candidate{Nonce: rand.Text(), PublicURL: publicURL, At: time.Now().UTC()}
		if err := dir.SaveCandidate(c); err != nil {
			slog.ErrorContext(ctx, "candidate not written", "err", err)
			return errors.New(i18n.T("nastavení nelze zapsat"))
		}
		defer func() {
			if err := dir.RemoveCandidate(); err != nil {
				slog.WarnContext(ctx, "candidate not removed", "err", err)
			}
		}()
		ctx, cancel := context.WithTimeout(ctx, publicConfirmWait)
		defer cancel()
		ticker := time.NewTicker(confirmPoll)
		defer ticker.Stop()
		for {
			if a := readAnswer(statusFile); a.Nonce == c.Nonce {
				if !a.OK {
					return errors.New(i18n.T("veřejná služba novou adresu nezvládla (podrobnosti: ./hub logs public)"))
				}
				return nil
			}
			select {
			case <-ctx.Done():
				return silent
			case <-ticker.C:
			}
		}
	}
}

// answerPublicChecks is the answering side, in the public service.
func answerPublicChecks(ctx context.Context, dir settings.Dir, statusFile string, every time.Duration,
	check func(context.Context, string) error) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	answered := ""
	for {
		c, err := dir.Candidate()
		if age := time.Since(c.At); err == nil && c.Nonce != "" && c.Nonce != answered && age < candidateTTL && age > -candidateTTL {
			checking, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := check(checking, c.PublicURL)
			cancel()
			if err != nil {
				slog.Error("public address refused", "err", err)
			}
			raw, _ := json.Marshal(publicAnswer{c.Nonce, err == nil}) // no unmarshalable field
			if err := settings.WriteFile(statusFile, raw, 0o644); err != nil {
				slog.Error("public check not answered", "err", err)
			} else {
				answered = c.Nonce
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
