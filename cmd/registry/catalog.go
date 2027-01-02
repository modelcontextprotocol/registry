package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/modelcontextprotocol/registry/internal/aicatalog"
	"github.com/modelcontextprotocol/registry/internal/config"
	"github.com/modelcontextprotocol/registry/internal/database"
	"github.com/modelcontextprotocol/registry/internal/telemetry"
)

func serveCatalog(ctx context.Context, cfg *config.Config, db *database.PostgreSQL) *aicatalog.Catalog {
	if cfg.AICatalogBucket == "" {
		catalog := aicatalog.New(prometheus.DefaultRegisterer, "local")
		go catalog.Run(ctx, db.VisitLatestRemoteServers)
		return catalog
	}
	catalog := aicatalog.New(prometheus.DefaultRegisterer, "reader")
	go func() {
		// Metadata credentials may be temporarily unavailable on pod startup.
		// Never fall back to a scan or prevent unrelated routes from starting.
		for ctx.Err() == nil {
			store, err := aicatalog.NewStore(ctx, cfg.AICatalogBucket)
			if err == nil {
				catalog.Subscribe(ctx, store)
				return
			}
			log.Printf("AI Catalog reader initialization failed: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(10 * time.Second):
			}
		}
	}()
	return catalog
}

// The singleton publisher serves only internal metrics and readiness. Pulumi
// waits for its first successful publication before switching the API pods.
func runCatalogPublisher(cfg *config.Config, metrics *telemetry.Metrics) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := aicatalog.NewStore(ctx, cfg.AICatalogBucket)
	if err != nil {
		return err
	}
	db, err := database.NewCatalogReader(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer db.Close()
	catalog := aicatalog.New(prometheus.DefaultRegisterer, "publisher")
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.PrometheusHandler())
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		if !catalog.Available() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
	server := &http.Server{Addr: cfg.ServerAddress, Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second}
	go catalog.Publish(ctx, store, db.VisitLatestRemoteServers)
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
