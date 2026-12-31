package studio

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
)

// Finding is one line of `hubd studio check`. Detail never holds a secret.
type Finding struct {
	Name   string
	OK     bool
	Detail string
}

// Check diagnoses the configuration without claiming any task, so the node
// tokens themselves are verified only by running the worker.
func Check(ctx context.Context, cfg *Config) []Finding {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out []Finding
	add := func(name string, err error, detail string) {
		if err != nil {
			detail = err.Error()
		}
		out = append(out, Finding{name, err == nil, detail})
	}
	add(i18n.T("konfigurace"), nil, i18n.T("načtena"))

	s, err := New(ctx, cfg)
	if err != nil {
		add("inference", err, "")
		return out
	}
	for _, f := range s.secretFiles() {
		_, err := readSecret(f)
		add(i18n.T("tajemství ")+f, err, i18n.T("čitelné jen pro vlastníka"))
	}

	if cfg.has(domain.TaskCodePropose) {
		var version bytes.Buffer
		home, err := os.MkdirTemp("", "familyhub-check-")
		if err == nil {
			defer os.RemoveAll(home)
			var code int
			code, err = run(ctx, home, []string{"PATH=" + defaultPath, "HOME=" + home}, "", &version, io.Discard, cfg.Claude.Path, "--version")
			if err == nil && code != 0 {
				err = &fail{code: i18n.T("claude --version skončil chybou")}
			}
		}
		add("Claude Code CLI", err, strings.TrimSpace(truncate(version.String(), 100)))
		_, err = exec.LookPath("git")
		add("git", err, i18n.T("nalezen"))
		if cfg.Sandbox == SandboxAuto {
			code, err := run(ctx, "/", nil, "", io.Discard, io.Discard, sandboxExec, "-p", "(version 1)(allow default)(deny network*)", "/usr/bin/true")
			if err == nil && code != 0 {
				err = &fail{code: i18n.T("sandbox-exec nefunguje")}
			}
			add(i18n.T("sandbox testů"), err, i18n.T("sandbox-exec funguje"))
		} else {
			add(i18n.T("sandbox testů"), nil, i18n.T("VYPNUT: testy kódu od modelu běží bez omezení"))
		}
		aliases := make([]string, 0, len(cfg.Projects))
		for a := range cfg.Projects {
			aliases = append(aliases, a)
		}
		slices.Sort(aliases)
		for _, alias := range aliases {
			p := cfg.Projects[alias]
			commit, err := resolveRef(ctx, p.Repo, p.Ref)
			if err != nil {
				err = &fail{code: i18n.T("repozitář nebo ref nenalezen")}
			}
			add(i18n.T("projekt ")+alias, err, "ref "+p.Ref+" = "+truncate(commit, 12))
			if !strings.Contains(p.TestCommand[0], "/") {
				// Looked up the same way the test run does it.
				found := slices.ContainsFunc(strings.Split(defaultPath, ":"), func(dir string) bool {
					st, err := os.Stat(dir + "/" + p.TestCommand[0])
					return err == nil && !st.IsDir()
				})
				err = nil
				if !found {
					err = &fail{code: i18n.T("příkaz není ve výchozí PATH, uveďte absolutní cestu")}
				}
				add(i18n.T("testovací příkaz ")+alias, err, p.TestCommand[0])
			}
		}
	}

	if s.text != nil {
		res, err := s.text.request(ctx, http.MethodGet, "/models", nil)
		if err != nil {
			err = &fail{code: i18n.T("koncový bod inference neodpovídá")}
		} else {
			res.Body.Close()
			if res.StatusCode != http.StatusOK {
				err = &fail{code: i18n.T("koncový bod inference vrátil ") + res.Status}
			}
		}
		add("inference", err, i18n.T("odpovídá, model ")+cfg.Inference.Model)
	}

	err = nil
	req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.HubURL, "/")+"/healthz", nil)
	if reqErr != nil {
		err = &fail{code: i18n.T("neplatná hub_url")}
	} else if res, doErr := http.DefaultClient.Do(req); doErr != nil {
		err = &fail{code: i18n.T("Hub není dostupný")}
	} else {
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			err = &fail{code: i18n.T("Hub vrátil ") + res.Status}
		}
	}
	add("Hub", err, i18n.T("dostupný (tokeny uzlů ověří až spuštění)"))
	return out
}
