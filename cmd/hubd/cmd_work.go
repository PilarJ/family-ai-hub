package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"time"

	"familyhub/internal/config"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/work"
)

func init() {
	commands["work-worker"] = command{i18n.T("pracovník firemní fronty: přehled faktur k datu (jen čtení)"), runWorkWorker}
	commands["work-adapter"] = command{i18n.T("referenční firemní adaptér nad testovacími fakturami (jen čtení)"), runWorkAdapter}
}

// runWorkWorker is the company queue's worker: outbound only, one kind of task,
// reading through the adapter.
func runWorkWorker(ctx context.Context, args []string) error {
	if err := prepareProcess("work-worker", args); err != nil {
		return err
	}
	var l config.Loader
	apiURL, token := l.Required("HUB_API_URL"), l.Required("HUB_NODE_TOKEN")
	adapterURL, key := l.Required("HUB_ADAPTER_URL"), l.Required("HUB_ADAPTER_KEY")
	if err := l.Err(); err != nil {
		return err
	}
	invoices, err := work.NewHTTPClient(adapterURL, key)
	if err != nil {
		return err
	}
	return runLoopWithMetrics(ctx, apiURL, token, work.Handler(invoices), domain.EngineLocal, "work-worker", "invoices")
}

func runWorkAdapter(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("work-adapter", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	var l config.Loader
	listen := l.String("HUB_LISTEN", "127.0.0.1:8095")
	key := l.Required("HUB_ADAPTER_KEY")
	file := l.String("HUB_WORK_INVOICES_FILE", "")
	if err := l.Err(); err != nil {
		return err
	}
	data, err := work.LoadData(file)
	if err != nil {
		return err
	}
	handler, err := work.NewAdapter(data, key)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: listen, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	slog.Info("work adapter listening", "addr", listen)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-stopped
	return nil
}
