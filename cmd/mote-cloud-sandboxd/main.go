// Command mote-cloud-sandboxd runs the local mock sandbox service. It launches
// real `mote serve` workers, one per sandbox key, and exposes them through one
// stable reverse-proxied address. Replace it with a real sandbox service that
// implements the same REST contract in production.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/zhimoe/mote/platform/cloud"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	listen := envOr("SANDBOXD_LISTEN", ":8095")
	dataDir := envOr("SANDBOXD_DATA_DIR", "./data/sandboxes")
	binary := envOr("MOTE_BINARY", "mote")
	advertise := envOr("SANDBOXD_ADVERTISE_URL", cloud.DefaultAdvertiseURL(listen))
	maxWorkers, _ := strconv.Atoi(envOr("SANDBOXD_MAX_WORKERS", "64"))
	maxUpload, _ := strconv.ParseInt(envOr("SANDBOXD_MAX_UPLOAD_BYTES", "52428800"), 10, 64)
	disableRuntimeEnv := !envBool("MOTE_SANDBOX_RUNTIME_ENV", false)
	daemon, err := cloud.NewSandboxDaemon(cloud.SandboxDaemonConfig{
		DataDir: dataDir, MoteBinary: binary, Listen: listen, AdvertiseURL: advertise,
		Token: os.Getenv("SANDBOXD_TOKEN"), DefaultMaxUpload: maxUpload, DisableRuntimeEnv: disableRuntimeEnv,
		Logger: logger, MaxWorkers: maxWorkers,
	})
	if err != nil {
		logger.Error("configure sandbox daemon", "error", err)
		os.Exit(1)
	}
	httpServer := &http.Server{
		Addr:              listen,
		Handler:           daemon.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
		_ = daemon.Shutdown(shutdownCtx)
	}()
	logger.Info("mote-cloud-sandboxd listening", "addr", listen, "advertise", advertise, "data_dir", dataDir, "mote_binary", binary)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error("sandbox daemon failed", "error", err)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return fallback
}
