package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"familyhub/internal/config"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/procstat"
	"familyhub/internal/worker"
)

func init() {
	commands["worker"] = command{i18n.T("pracovník fronty home pro návrhy (HUB_WORKER_MODE simulator|ha-bridge)"), runWorker}
	commands["applier"] = command{i18n.T("nasazuje schválené návrhy (HUB_VERIFIER demo|ha)"), runApplier}
}

func runWorker(ctx context.Context, args []string) error {
	if err := prepareProcess("worker", args); err != nil {
		return err
	}
	var l config.Loader
	demo := l.Bool("HUB_DEMO", false)
	mode := l.String("HUB_WORKER_MODE", map[bool]string{true: "simulator", false: "ha-bridge"}[demo])
	apiURL, token := l.Required("HUB_API_URL"), l.Required("HUB_NODE_TOKEN")
	target := l.Required("HUB_TARGET_DIR")
	policy := workerPolicy(&l, demo)

	var handler worker.Handler
	// The simulator stays on this host; the bridge runs Claude Code.
	engine := domain.EngineLocal
	switch mode {
	case "simulator":
		if !demo {
			return errors.New(i18n.T("simulátor běží jen v demo režimu (HUB_DEMO=true)"))
		}
		handler = (&worker.Simulator{Dir: target, Policy: policy}).Handle
	case "ha-bridge":
		engine = domain.EngineCloud
		budget, err := strconv.ParseFloat(l.String("HUB_CLAUDE_MAX_BUDGET_USD", "1"), 64)
		if err != nil || budget <= 0 {
			return errors.New(i18n.T("HUB_CLAUDE_MAX_BUDGET_USD musí být kladné číslo"))
		}
		b := &worker.Bridge{
			ConfigDir: target, WorkDir: l.String("HUB_WORK_DIR", ""), Policy: policy,
			ClaudeBin:    l.String("HUB_CLAUDE_BIN", "claude"),
			OAuthToken:   l.Required("CLAUDE_CODE_OAUTH_TOKEN"),
			Model:        l.String("HUB_CLAUDE_MODEL", ""),
			MaxTurns:     l.Int("HUB_CLAUDE_MAX_TURNS", 25),
			MaxBudgetUSD: budget,
			Timeout:      l.Duration("HUB_CLAUDE_TIMEOUT", 10*time.Minute),
		}
		if b.MaxTurns <= 0 || b.Timeout <= 0 {
			return errors.New(i18n.T("HUB_CLAUDE_MAX_TURNS a HUB_CLAUDE_TIMEOUT musí být kladné"))
		}
		runAs, err := claudeAccount(l.String("HUB_CLAUDE_RUN_AS", ""), os.Geteuid())
		if err != nil {
			return err
		}
		if b.RunAs = runAs; runAs != nil {
			if err := closeDataDir(os.Getenv("HUB_OPTIONS_FILE")); err != nil {
				return err
			}
		}
		handler = b.Handle
	default:
		return fmt.Errorf(i18n.T("neznámý HUB_WORKER_MODE %q"), mode)
	}
	if err := l.Err(); err != nil {
		return err
	}
	return runLoopWithMetrics(ctx, apiURL, token, handler, engine, "worker", mode)
}

func runApplier(ctx context.Context, args []string) error {
	if err := prepareProcess("applier", args); err != nil {
		return err
	}
	var l config.Loader
	demo := l.Bool("HUB_DEMO", false)
	mode := l.String("HUB_VERIFIER", map[bool]string{true: "demo", false: "ha"}[demo])
	apiURL, token := l.Required("HUB_API_URL"), l.Required("HUB_NODE_TOKEN")
	target, backups := l.Required("HUB_TARGET_DIR"), l.Required("HUB_BACKUP_DIR")
	policy := workerPolicy(&l, demo)

	var verifier worker.Verifier
	switch mode {
	case "demo":
		if !demo {
			return errors.New(i18n.T("demo ověření běží jen v demo režimu (HUB_DEMO=true)"))
		}
		verifier = &worker.DemoVerifier{Dir: target}
	case "ha":
		haToken := l.String("HUB_HA_TOKEN", os.Getenv("SUPERVISOR_TOKEN"))
		haURL := l.Required("HUB_HA_URL")
		if err := l.Err(); err != nil {
			return err
		}
		v, err := worker.NewHAVerifier(haURL, haToken)
		if err != nil {
			return err
		}
		verifier = v
	default:
		return fmt.Errorf(i18n.T("neznámý HUB_VERIFIER %q"), mode)
	}
	if err := l.Err(); err != nil {
		return err
	}
	applier, err := worker.NewApplier(target, backups, policy, verifier)
	if err != nil {
		return err
	}
	return runLoopWithMetrics(ctx, apiURL, token, applier.Handle, domain.EngineLocal, "applier", mode)
}

// workerPolicy is shared by the proposing worker and the applier. Without
// HUB_AUTO_APPLY_ENTITIES nothing is deployed automatically; the demo lists its
// own fictional devices.
func workerPolicy(l *config.Loader, demo bool) worker.Policy {
	entities := l.List("HUB_AUTO_APPLY_ENTITIES")
	if demo && len(entities) == 0 {
		entities = worker.DemoAutoEntities
	}
	return worker.NewPolicy(l.List("HUB_ALLOWED_FILES"), l.List("HUB_DENY_KEYWORDS")).WithAutoApply(entities)
}

func runLoopWithMetrics(ctx context.Context, apiURL, token string, handler worker.Handler, engine domain.Engine, role, mode string) error {
	var l config.Loader
	listen, metricsToken := l.String("HUB_LISTEN", ""), l.String("HUB_METRICS_TOKEN", "")
	if err := l.Err(); err != nil {
		return err
	}
	client, err := worker.NewClient(apiURL, token)
	if err != nil {
		return err
	}
	loop := &worker.Loop{Client: client, Handler: handler, Version: Version, Engine: engine}
	slog.Info(role+" started", "mode", mode, "version", Version)
	if listen == "" {
		return loop.Run(ctx)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	if metricsToken != "" {
		want := sha256.Sum256([]byte("Bearer " + metricsToken))
		mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
			got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
			if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			loop.WriteMetrics(w)
			if rss, peak, ok := procstat.Memory(); ok {
				fmt.Fprintf(w, "hub_process_resident_memory_bytes %d\nhub_process_peak_resident_memory_bytes %d\n", rss, peak)
			}
		})
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- serveAll(ctx, []*http.Server{newHTTPServer(listen, mux)}, "", "")
		cancel() // a listener that cannot start stops the worker
	}()
	err = loop.Run(ctx)
	cancel()
	return errors.Join(err, <-served)
}

// prepareProcess handles the Home Assistant app specifics: options from
// HUB_OPTIONS_FILE become environment variables.
func prepareProcess(name string, args []string) error {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf(i18n.T("hubd %s nepřijímá argumenty, nastavuje se proměnnými HUB_*"), name)
	}
	if path := os.Getenv("HUB_OPTIONS_FILE"); path != "" {
		return loadOptions(path)
	}
	return nil
}

// appOptions lists the accepted keys of /data/options.json of the HA apps.
var appOptions = map[string]string{
	"api_url": "HUB_API_URL", "node_token": "HUB_NODE_TOKEN", "claude_code_oauth_token": "CLAUDE_CODE_OAUTH_TOKEN",
	"claude_model": "HUB_CLAUDE_MODEL", "claude_max_turns": "HUB_CLAUDE_MAX_TURNS",
	"claude_max_budget_usd": "HUB_CLAUDE_MAX_BUDGET_USD", "claude_timeout": "HUB_CLAUDE_TIMEOUT",
	"deny_keywords": "HUB_DENY_KEYWORDS", "auto_apply_entities": "HUB_AUTO_APPLY_ENTITIES",
	// A Hub on the home network uses its own certificate authority. Go reads
	// SSL_CERT_FILE in addition to the system certificate directory.
	"ca_file": "SSL_CERT_FILE",
}

func loadOptions(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf(i18n.T("volby aplikace: %w"), err)
	}
	var options map[string]any
	if err := json.Unmarshal(raw, &options); err != nil {
		return errors.New(i18n.T("volby aplikace nejsou platný JSON")) // the file holds tokens
	}
	for key, value := range options {
		env, ok := appOptions[key]
		if !ok {
			return fmt.Errorf(i18n.T("neznámá volba aplikace %q"), key)
		}
		var s string
		switch v := value.(type) {
		case string:
			s = v
		case float64:
			s = strconv.FormatFloat(v, 'f', -1, 64)
		case []any:
			parts := make([]string, len(v))
			for i, p := range v {
				parts[i] = fmt.Sprint(p)
			}
			s = strings.Join(parts, ",")
		default:
			return fmt.Errorf(i18n.T("volba %q má nepodporovaný typ"), key)
		}
		if s == "" {
			continue
		}
		if err := os.Setenv(env, s); err != nil {
			return err
		}
	}
	return nil
}

// claudeAccount parses HUB_CLAUDE_RUN_AS ("uid:gid"). A bridge running as root
// must have it: the CLI never runs as root.
func claudeAccount(spec string, euid int) (*syscall.Credential, error) {
	if spec == "" {
		if euid == 0 {
			return nil, errors.New(i18n.T("bridge spuštěný jako root vyžaduje HUB_CLAUDE_RUN_AS"))
		}
		return nil, nil
	}
	u, g, ok := strings.Cut(spec, ":")
	uid, err1 := strconv.ParseUint(u, 10, 32)
	gid, err2 := strconv.ParseUint(g, 10, 32)
	if !ok || err1 != nil || err2 != nil || uid == 0 || gid == 0 {
		return nil, errors.New(i18n.T("HUB_CLAUDE_RUN_AS musí být uid:gid neprivilegovaného uživatele"))
	}
	if euid != 0 {
		return nil, errors.New(i18n.T("HUB_CLAUDE_RUN_AS vyžaduje spuštění jako root"))
	}
	return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
}

// closeDataDir makes the directory holding the options file (tokens) readable
// by its owner only, whatever mode the Supervisor gave the file.
func closeDataDir(optionsFile string) error {
	if optionsFile == "" {
		return nil
	}
	if err := os.Chmod(filepath.Dir(optionsFile), 0o700); err != nil {
		return fmt.Errorf(i18n.T("volby aplikace nelze uzavřít: %w"), err)
	}
	return nil
}
