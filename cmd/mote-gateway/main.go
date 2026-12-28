// Command mote-gateway runs the multi-tenant Mote web gateway.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/zhimoe/mote/platform/gateway"
)

func defaultGatewayDataDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".local", "share", "mote-gateway")
	}
	return filepath.Join(".", ".mote-gateway")
}

func main() {
	var (
		listen          = flag.String("listen", "127.0.0.1:8090", "HTTP listen address (place behind TLS)")
		dataDir         = flag.String("data-dir", defaultGatewayDataDir(), "gateway data directory")
		dbPath          = flag.String("db", "", "gateway SQLite path (default <data-dir>/gateway.db)")
		objectDir       = flag.String("objects", "", "object storage directory (default <data-dir>/objects)")
		image           = flag.String("worker-image", "", "container image containing the mote binary")
		network         = flag.String("worker-network", "bridge", "Docker network for workspace workers")
		hostBind        = flag.String("worker-bind", "127.0.0.1", "loopback IP for published worker ports")
		portStart       = flag.Int("worker-port-start", 42000, "first host port for workspace workers")
		portEnd         = flag.Int("worker-port-end", 42999, "last host port for workspace workers")
		backupDir       = flag.String("backup-dir", "", "workspace snapshot directory (default <data-dir>/backups)")
		cpus            = flag.String("worker-cpus", "1", "CPU limit per workspace worker")
		memory          = flag.String("worker-memory", "1g", "memory limit per workspace worker")
		pids            = flag.Int("worker-pids", 256, "PID limit per workspace worker")
		waitReady       = flag.Bool("wait-ready", true, "wait for worker /readyz before publishing a workspace")
		readyTimeout    = flag.Duration("ready-timeout", 30*time.Second, "worker readiness timeout")
		sessionTTL      = flag.Duration("session-ttl", 7*24*time.Hour, "login session lifetime")
		secureCookies   = flag.Bool("secure-cookies", true, "set Secure on session cookies (disable only for local HTTP testing)")
		disableRegister = flag.Bool("disable-registration", false, "disable self-registration")
		signedTTL       = flag.Duration("signed-url-ttl", 10*time.Minute, "object upload/download URL lifetime")
	)
	flag.Parse()

	if err := os.MkdirAll(*dataDir, 0o700); err != nil {
		slog.Error("create data dir", "error", err)
		os.Exit(1)
	}
	if *dbPath == "" {
		*dbPath = filepath.Join(*dataDir, "gateway.db")
	}
	if *objectDir == "" {
		*objectDir = filepath.Join(*dataDir, "objects")
	}
	if *backupDir == "" {
		*backupDir = filepath.Join(*dataDir, "backups")
	}
	st, err := gateway.OpenStore(*dbPath)
	if err != nil {
		slog.Error("open gateway store", "error", err)
		os.Exit(1)
	}
	closeStore := func() {
		if closeErr := st.Close(); closeErr != nil {
			slog.Warn("close gateway store", "error", closeErr)
		}
	}
	objects, err := gateway.NewLocalObjectStore(*objectDir)
	if err != nil {
		closeStore()
		slog.Error("open object store", "error", err)
		os.Exit(1)
	}
	var runner gateway.Runner
	if *image != "" {
		docker, err := gateway.NewDockerRunner(gateway.DockerConfig{
			Image: *image, Network: *network, HostBind: *hostBind,
			CPUs: *cpus, Memory: *memory, PidsLimit: *pids,
			PortStart: *portStart, PortEnd: *portEnd, BackupDir: *backupDir,
		})
		if err != nil {
			closeStore()
			slog.Error("configure docker runner", "error", err)
			os.Exit(1)
		}
		runner = docker
	} else {
		slog.Warn("worker-image is empty; workspace provisioning is disabled")
	}
	srv, err := gateway.NewServer(st, objects, runner, gateway.Config{
		ObjectDir: *objectDir, TempDir: filepath.Join(*dataDir, "tmp"),
		SessionTTL: *sessionTTL, SecureCookies: *secureCookies,
		DisableRegistration: *disableRegister, WaitReady: *waitReady, ReadyTimeout: *readyTimeout,
		SigningKey: []byte(os.Getenv("MOTE_GATEWAY_SIGNING_KEY")), SignedTTL: *signedTTL,
	})
	if err != nil {
		closeStore()
		slog.Error("create gateway", "error", err)
		os.Exit(1)
	}
	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	stopShutdown := context.AfterFunc(ctx, func() {
		defer close(shutdownDone)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			slog.Warn("gateway shutdown", "error", err)
		}
	})
	slog.Info("mote gateway listening", "addr", *listen, "data_dir", *dataDir, "worker_provisioning", runner != nil)
	serveErr := httpServer.ListenAndServe()
	if !stopShutdown() {
		<-shutdownDone
	}
	closeStore()
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, serveErr)
		os.Exit(1)
	}
}
