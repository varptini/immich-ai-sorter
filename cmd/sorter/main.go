// Command sorter classifies Immich photos with a vision model and files junk into albums.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/varptini/immich-ai-sorter/internal/config"
	"github.com/varptini/immich-ai-sorter/internal/health"
	"github.com/varptini/immich-ai-sorter/internal/immich"
	"github.com/varptini/immich-ai-sorter/internal/sorter"
	"github.com/varptini/immich-ai-sorter/internal/store"
	"github.com/varptini/immich-ai-sorter/internal/vision"
)

func main() {
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	extra := make([]vision.Category, 0, len(cfg.CustomCategories))
	for _, c := range cfg.CustomCategories {
		extra = append(extra, vision.Category{ID: c.ID, Description: c.Description})
	}
	providers := make([]vision.Provider, 0, len(cfg.AIProviders))
	for _, p := range cfg.AIProviders {
		providers = append(providers, vision.Provider{Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, Model: p.Model})
	}
	vc := vision.NewChain(providers, cfg.AITimeout, extra...)
	if cfg.OmitTemperature {
		vc.SetTemperature(nil) // reasoning models may reject the parameter
	} else if cfg.AITemperature != 0 {
		t := cfg.AITemperature
		vc.SetTemperature(&t)
	}
	for i, p := range providers {
		slog.Info("ai provider", "order", i+1, "name", p.Name, "model", p.Model)
	}
	s := sorter.New(cfg, immich.New(cfg.ImmichURL, cfg.ImmichAPIKey), vc, st)

	if cfg.HealthAddr != "" {
		srv := &http.Server{Addr: cfg.HealthAddr, Handler: health.Handler(s.Health()), ReadHeaderTimeout: 5 * time.Second}
		go func() {
			slog.Info("health server listening", "addr", cfg.HealthAddr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("health server", "err", err)
			}
		}()
		go func() {
			<-ctx.Done()
			shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutCtx)
		}()
	}

	slog.Info("starting", "dry_run", cfg.DryRun, "interval", cfg.ScanInterval, "workers", cfg.Workers)
	if err := s.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	slog.Info("stopped")
	return nil
}
