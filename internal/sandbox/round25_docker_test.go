package sandbox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

func newDockerIntegrationManager(t *testing.T) *Manager {
	t.Helper()
	if os.Getenv("AT_RUN_DOCKER_TESTS") != "1" {
		t.Skip("set AT_RUN_DOCKER_TESTS=1 to run Docker integration tests")
	}
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:          dir,
		DBPath:           filepath.Join(dir, "test.db"),
		SandboxWorkspace: filepath.Join(dir, "workspace"),
		RuntimeDir:       filepath.Join(dir, "runtime"),
		SandboxRuntime:   "docker",
		SandboxNetwork:   "none",
		SandboxImage:     envOrDefault("AT_TEST_SANDBOX_IMAGE", "ai-terminal-sandbox:alpine"),
		SandboxMemory:    "256m",
		SandboxCPUs:      0.5,
		SandboxPidsLimit: 128,
		ExecTimeout:      5 * time.Second,
		OutputLimit:      1024,
		MaxOutputBytes:   1 << 20,
		WorkspaceQuota:   1 << 30,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	store, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	m := New(cfg, store)
	if m.docker() == nil {
		store.Close()
		t.Skip("docker unavailable")
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = m.removeManagedExcept(ctx, "")
		_ = store.Close()
	})
	return m
}

func TestDockerExecCancelKillsEscapedDescendant(t *testing.T) {
	m := newDockerIntegrationManager(t)
	ctx := context.Background()
	if _, err := m.Exec(ctx, "printf ready", 5*time.Second); err != nil {
		t.Fatalf("ensure sandbox: %v", err)
	}
	meta, err := m.store.GetSandbox(DefaultID)
	if err != nil {
		t.Fatal(err)
	}
	hostPIDFile := filepath.Join(m.cfg.SandboxWorkspace, "escaped.pid")
	command := `env -i setsid sh -c 'echo $$ > /workspace/escaped.pid; sleep 30' >/dev/null 2>&1 & sleep 30`
	runCtx, cancelRun := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := m.Exec(runCtx, command, time.Hour)
		done <- err
	}()
	var pid int
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(hostPIDFile)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pid <= 0 {
		cancelRun()
		<-done
		t.Fatal("escaped descendant did not start")
	}
	cancelRun()
	select {
	case err := <-done:
		_ = err
	case <-time.After(10 * time.Second):
		t.Fatal("Exec cancellation did not return")
	}
	checkCtx, cancelCheck := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCheck()
	_, code, err := m.execRaw(checkCtx, meta.ContainerID, []string{"sh", "-c", fmt.Sprintf("kill -0 %d 2>/dev/null", pid)})
	if err != nil {
		t.Fatalf("probe escaped pid: %v", err)
	}
	if code == 0 {
		t.Fatalf("escaped descendant %d survived Exec cancellation", pid)
	}
}

func TestDockerSessionIgnoresWritableStartScript(t *testing.T) {
	m := newDockerIntegrationManager(t)
	ctx := context.Background()
	dir := filepath.Join(m.cfg.RuntimeDir, "sessions", "docker-sess")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "owner"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "start.sh"), []byte("#!/bin/sh\ntouch /workspace/start-pwned\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExecSession(ctx, "printf ok", "docker-sess", 5*time.Second, SessionAccess{UserID: 1}); err != nil {
		t.Fatalf("ExecSession: %v", err)
	}
	_ = m.CloseSession(ctx, "docker-sess", SessionAccess{Admin: true})
	if _, err := os.Lstat(filepath.Join(m.cfg.SandboxWorkspace, "start-pwned")); !os.IsNotExist(err) {
		t.Fatalf("writable start.sh was executed in Docker: %v", err)
	}
}
