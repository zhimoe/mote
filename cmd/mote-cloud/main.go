// Command mote-cloud runs the stateless Mote Cloud control plane.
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

	"github.com/zhimoe/mote/platform/cloud"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	cfg, err := cloud.LoadConfig()
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, cache, err := connectWithRetry(ctx, cfg, logger)
	if err != nil {
		logger.Error("dependencies unavailable", "error", err)
		os.Exit(1)
	}
	defer store.Close()
	defer cache.Close()

	objects, err := cloud.NewCOSClient(cfg.COS)
	if err != nil {
		logger.Error("configure cos", "error", err)
		os.Exit(1)
	}
	sandbox := cloud.NewHTTPSandboxClient(cfg.SandboxURL, cfg.SandboxToken)
	srv, err := cloud.NewServer(cfg, store, cache, objects, sandbox, logger)
	if err != nil {
		logger.Error("create server", "error", err)
		os.Exit(1)
	}
	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()
	logger.Info("mote-cloud listening", "addr", cfg.Listen, "instance", cfg.InstanceID, "model", cfg.LLM.Model, "llm_provider", cfg.LLM.Provider, "max_upload_bytes", cfg.MaxUploadBytes)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func connectWithRetry(ctx context.Context, cfg cloud.Config, logger *slog.Logger) (*cloud.Store, *cloud.RedisCluster, error) {
	deadline := time.Now().Add(75 * time.Second)
	var lastErr error
	for attempt := 1; ; attempt++ {
		attemptCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		store, err := cloud.OpenStore(attemptCtx, cfg.MySQLDSN)
		if err == nil {
			cache, cerr := cloud.NewRedisCluster(attemptCtx, cfg.RedisAddrs, cfg.RedisUsername, cfg.RedisPassword)
			cancel()
			if cerr == nil {
				return store, cache, nil
			}
			_ = store.Close()
			err = cerr
		} else {
			cancel()
		}
		lastErr = err
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, nil, lastErr
		}
		logger.Warn("waiting for mysql / redis cluster", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}
