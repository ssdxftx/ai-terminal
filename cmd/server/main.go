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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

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
	// Local commands run under a separate sandbox group and need group access
	// to workspace and runtime files. The database remains root-owned 0600.
	umask := os.FileMode(0o077)
	if cfg.SandboxRuntime == "local" {
		umask = 0o007
	}
	syscall.Umask(int(umask))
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
	if mgr.Runtime() == "local" {
		if os.Getenv("AT_LOCAL_CONTAINER") != "1" && os.Getenv("AT_LOCAL_ALLOW_HOST") != "1" {
			logger.Error("local runtime requires the container boundary; set AT_LOCAL_ALLOW_HOST=1 only for an isolated single-user host")
			os.Exit(1)
		}
		if os.Geteuid() == 0 && !mgr.LocalDropsPrivileges() {
			logger.Error("local runtime requires a separate sandbox user; install su-exec and create the sandbox user, or use the Docker runtime")
			os.Exit(1)
		}
		uid, gid := mgr.LocalSandboxIDs()
		groups := mgr.LocalSandboxGroups()
		if !mgr.LocalDropsPrivileges() {
			uid, gid = os.Geteuid(), os.Getegid()
			groups, _ = os.Getgroups()
		}
		if path, accessible := sandboxDockerSocketAccess(uid, gid, groups); accessible {
			logger.Error("docker socket is accessible to local commands; do not mount it in local mode or restrict its permissions", "socket", path)
			os.Exit(1)
		}
		for _, path := range dockerSocketPaths(uid) {
			if _, err := os.Stat(path); err == nil {
				logger.Error("docker socket must not be mounted in local mode; remove the mount or use the Docker runtime", "socket", path)
				os.Exit(1)
			}
		}
		if mgr.LocalDropsPrivileges() {
			logger.Info("sandbox runtime ready", "runtime", "local", "commands_user", mgr.LocalCommandUser(), "workspace", cfg.SandboxWorkspace)
			if os.Getenv("AT_LOCAL_CONTAINER") != "1" {
				logger.Warn("local runtime is not marked as containerized; UID-wide reset cleanup is disabled")
			}
		} else {
			logger.Warn("local sandbox shares the server UID; run the image as root so commands can drop to the sandbox user, or use the Docker runtime")
		}
	} else if mgr.Available() {
		logger.Info("docker available", "image", cfg.SandboxImage)
	} else {
		logger.Warn("docker unavailable; MCP terminal tools will fail until Docker is reachable")
	}

	mcpSrv := mcp.New(mgr, store, cfg.PublicBaseURL, cfg.TrustedProxies)
	api := httpapi.New(cfg, store, mgr, mcpSrv)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	checkCtx, checkCancel := context.WithTimeout(ctx, 5*time.Second)
	if mgr.Runtime() == "docker" && mgr.Available() && !mgr.UsesUserns(checkCtx) {
		logger.Warn("docker is running rootful without userns-remap; use rootless Docker or userns-remap for multi-user hosts")
	}
	checkCancel()
	for _, dir := range []string{cfg.SandboxWorkspace, cfg.RuntimeDir} {
		if !hasNoSuid(dir) {
			logger.Warn("sandbox directory is on a suid-capable filesystem; use a nosuid mount or a user namespace", "dir", dir)
		}
	}

	mgr.StartIdleReaper(ctx)
	mgr.StartJobReconciler(ctx)
	mgr.StartJobCleaner(ctx, 7*24*time.Hour)
	var background sync.WaitGroup
	api.RunMaintenance(ctx, &background)
	background.Add(1)
	go func() {
		defer background.Done()
		cleanupSessions(ctx, store, logger)
	}()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Per-response read deadlines in setResponseDeadlines cover request
		// bodies. A server-wide ReadTimeout would also fire on long-lived GET
		// listening streams and cancel healthy MCP/SSE sessions.
		ReadTimeout: 0,
		// SSE and MCP streams need an unbounded write timeout; regular API and
		// static requests get per-response write deadlines in the middleware.
		WriteTimeout: 0,
		IdleTimeout:  120 * time.Second,
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", cfg.ListenAddr, "data", cfg.DataDir)
		serveErr <- srv.ListenAndServe()
	}()

	var fatalServeErr error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatalServeErr = err
			logger.Error("http server", "err", err)
			stop()
		}
	}
	logger.Info("shutting down")
	// Give each phase its own deadline; a slow MCP/SSE drain must not leave
	// the maintenance wait or database cleanup with an already-expired context.
	api.Shutdown()
	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := mcpSrv.Shutdown(mcpCtx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Warn("mcp shutdown", "err", err)
	}
	mcpCancel()
	httpCtx, httpCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := srv.Shutdown(httpCtx); err != nil {
		logger.Error("shutdown", "err", err)
	}
	httpCancel()
	// Wait for maintenance goroutines before the deferred store.Close runs.
	// The signal context is already canceled at this point.
	bgCtx, bgCancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := mgr.WaitBackground(bgCtx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Warn("background shutdown", "err", err)
	}
	bgCancel()
	waitDone := make(chan struct{})
	go func() {
		background.Wait()
		close(waitDone)
	}()
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 10*time.Second)
	select {
	case <-waitDone:
	case <-waitCtx.Done():
		logger.Warn("background cleanup did not stop before shutdown deadline")
	}
	waitCancel()
	if fatalServeErr != nil {
		// os.Exit skips deferred cleanup. Close SQLite explicitly so WAL data
		// is checkpointed before the process terminates.
		if err := mgr.Close(); err != nil {
			logger.Warn("sandbox close", "err", err)
		}
		if err := store.Close(); err != nil {
			logger.Warn("database close", "err", err)
		}
		os.Exit(1)
	}
}

func hasNoSuid(path string) bool {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return false
	}
	return st.Flags&unix.ST_NOSUID != 0
}

func dockerSocketPaths(extraUIDs ...int) []string {
	paths := []string{
		"/var/run/docker.sock", "/run/docker.sock",
		"/run/podman/podman.sock", "/var/run/podman/podman.sock",
		"/run/containerd/containerd.sock", "/var/run/containerd/containerd.sock",
		"/run/crio/crio.sock", "/var/run/crio/crio.sock",
	}
	for _, name := range []string{"DOCKER_HOST", "CONTAINER_HOST"} {
		host := strings.TrimSpace(os.Getenv(name))
		if strings.HasPrefix(host, "unix://") {
			path := strings.TrimPrefix(host, "unix://")
			if path != "" {
				paths = append(paths, path)
			}
		}
	}
	if dir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); dir != "" {
		paths = append(paths,
			dir+"/docker.sock",
			dir+"/podman/podman.sock",
		)
	}
	uids := []int{os.Getuid()}
	uids = append(uids, extraUIDs...)
	seen := make(map[int]struct{}, len(uids))
	for _, uid := range uids {
		if uid <= 0 {
			continue
		}
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		base := "/run/user/" + strconv.Itoa(uid)
		paths = append(paths,
			base+"/docker.sock",
			base+"/podman/podman.sock",
		)
	}
	return paths
}

func sandboxDockerSocketAccess(uid, gid int, groups []int) (string, bool) {
	if uid <= 0 || gid <= 0 {
		return "", false
	}
	for _, path := range dockerSocketPaths(uid) {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			continue
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		perm := info.Mode().Perm()
		if int(st.Uid) == uid && perm&0o200 != 0 {
			return path, true
		}
		for _, group := range groups {
			if int(st.Gid) == group && perm&0o020 != 0 {
				return path, true
			}
		}
		if perm&0o002 != 0 {
			return path, true
		}
	}
	return "", false
}

func cleanupSessions(ctx context.Context, store *db.Store, logger *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if ctx.Err() != nil {
				return
			}
			if err := store.CleanupExpiredSessions(); err != nil {
				logger.Warn("cleanup sessions", "err", err)
			}
			if ctx.Err() != nil {
				return
			}
			if err := store.RestrictFiles(); err != nil {
				logger.Warn("restrict database files", "err", err)
			}
			if _, err := store.DeleteAuditBeforeContext(ctx, time.Now().Add(-30*24*time.Hour).Unix()); err != nil {
				if ctx.Err() != nil {
					return
				}
				logger.Warn("cleanup audit logs", "err", err)
			}
		}
	}
}
