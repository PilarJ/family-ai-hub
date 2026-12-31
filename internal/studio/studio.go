package studio

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/worker"
)

// Studio holds the handlers built from one configuration.
type Studio struct {
	cfg  *Config
	text *inference
}

func New(ctx context.Context, cfg *Config) (*Studio, error) {
	s := &Studio{cfg: cfg}
	for _, n := range cfg.Nodes {
		if slices.Contains(n.Handlers, domain.TaskTextSummarize) {
			in, err := newInference(ctx, cfg.Inference, n.Engine)
			if err != nil {
				return nil, err
			}
			s.text = in
		}
	}
	return s, nil
}

// Handler serves only the task types listed for one node.
func (s *Studio) Handler(types []string) worker.Handler {
	return func(ctx context.Context, a *domain.Assignment, r worker.Reporter) domain.WorkResult {
		if a.Operation != domain.OpPropose || !slices.Contains(types, a.Type) {
			return failed("unsupported", i18n.T("Tento worker takový úkol nezpracovává."))
		}
		switch a.Type {
		case domain.TaskCodePropose:
			return s.code(ctx, a, r)
		case domain.TaskTextSummarize:
			return s.text.summarize(ctx, a)
		}
		return failed("unsupported", i18n.T("Tento worker takový úkol nezpracovává."))
	}
}

// Run polls the Hub with one loop per node until ctx is cancelled.
func (s *Studio) Run(ctx context.Context, version string) error {
	var loops []*worker.Loop
	for _, n := range s.cfg.Nodes {
		token, err := readSecret(n.TokenFile)
		if err != nil {
			return err
		}
		client, err := worker.NewClient(s.cfg.HubURL, token)
		if err != nil {
			return err
		}
		// Claude Code always sends content to the cloud, whatever is configured.
		engine := n.Engine
		if slices.Contains(n.Handlers, domain.TaskCodePropose) {
			engine = domain.EngineCloud
		}
		loops = append(loops, &worker.Loop{Client: client, Handler: s.Handler(n.Handlers), Version: version, Engine: engine})
	}
	if s.cfg.has(domain.TaskCodePropose) {
		if err := s.removeStale(24 * time.Hour); err != nil {
			return err
		}
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(loops))
	var wg sync.WaitGroup
	for i, l := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if errs[i] = l.Run(ctx); errs[i] != nil {
				cancel()
			}
		}()
	}
	slog.Info("studio worker started", "nodes", len(loops))
	wg.Wait()
	return errors.Join(errs...)
}
