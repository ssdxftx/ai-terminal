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

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/httpapi"
	"github.com/ssdxftx/ai-terminal/internal/mcp"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("load config", "err", err)
		os.Exit(1)
	}
	if err := cfg.EnsureDirs(); err != nil {
		logger.Error("prepare directories", "err", err)
		os.Exit(1)
	}

	store, err := db.Open(cfg.DBPath)
	if err != nil {
		logger.Error("open database", "err", err)
		os.Exit(1)
	}
	defer store.Close()

	mgr := sandbox.New(cfg, store)
	defer mgr.Close()
	if mgr.Available() {
		logger.Info("docker available", "image", cfg.SandboxImage)
	} else {
		logger.Warn("docker unavailable; MCP terminal tools will fail until Docker is reachable")
	}

	mcpSrv := mcp.New(mgr, store, cfg.PublicBaseURL)
	api := httpapi.New(cfg, store, mgr, mcpSrv)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	mgr.StartIdleReaper(ctx)
	api.RunMaintenance(ctx)
	go cleanupSessions(ctx, store, logger)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       5 * time.Minute,
		// SSE and MCP streams need an unbounded write timeout; regular API and
		// static requests get per-response write deadlines in the middleware.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		logger.Info("server listening", "addr", cfg.ListenAddr, "data", cfg.DataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("http server", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("shutdown", "err", err)
	}
}

func cleanupSessions(ctx context.Context, store *db.Store, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := store.CleanupExpiredSessions(); err != nil {
				logger.Warn("cleanup sessions", "err", err)
			}
			if _, err := store.DeleteAuditBefore(time.Now().Add(-30 * 24 * time.Hour).Unix()); err != nil {
				logger.Warn("cleanup audit logs", "err", err)
			}
		}
	}
}
