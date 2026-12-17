package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

func newLocalTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:          dir,
		DBPath:           filepath.Join(dir, "test.db"),
		SandboxWorkspace: filepath.Join(dir, "workspace"),
		RuntimeDir:       filepath.Join(dir, "runtime"),
		SandboxRuntime:   "local",
		SandboxNetwork:   "bridge",
		SandboxMemory:    "256m",
		ExecTimeout:      5 * time.Second,
		OutputLimit:      1024,
		MaxOutputBytes:   1 << 20,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	store, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return &Manager{cfg: cfg, store: store, runtimeMode: "local", networkMode: "bridge"}
}

func TestLocalExecAndReset(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	res, err := m.Exec(ctx, "printf '%s' local-ok", 5*time.Second)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "local-ok" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if _, err := m.Exec(ctx, "printf data > created.txt", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := m.Reset(ctx, true); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.cfg.SandboxWorkspace, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("workspace was not wiped: %v", err)
	}
	res, err = m.Exec(ctx, "pwd", 5*time.Second)
	if err != nil || !strings.Contains(res.Stdout, m.cfg.SandboxWorkspace) {
		t.Fatalf("exec after reset: %+v err=%v", res, err)
	}
}

func TestLocalExecRecreatesDeletedDirs(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	if _, err := m.Exec(ctx, "true", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(m.cfg.SandboxWorkspace); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(m.cfg.RuntimeDir); err != nil {
		t.Fatal(err)
	}
	res, err := m.Exec(ctx, "printf recreated", 5*time.Second)
	if err != nil {
		t.Fatalf("exec after delete: %v", err)
	}
	if res.Stdout != "recreated" {
		t.Fatalf("stdout = %q", res.Stdout)
	}
	for _, dir := range []string{m.cfg.SandboxWorkspace, m.cfg.RuntimeDir} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("%s was not recreated: %v", dir, err)
		}
	}
}

func TestLocalExecTimeout(t *testing.T) {
	m := newLocalTestManager(t)
	res, err := m.Exec(context.Background(), "sleep 5", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if !res.TimedOut {
		t.Fatalf("expected timeout, got %+v", res)
	}
}

func TestLocalStats(t *testing.T) {
	m := newLocalTestManager(t)
	st, err := m.Stats(context.Background())
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	if st.MemLimit <= 0 {
		t.Fatalf("expected a memory limit, got %+v", st)
	}
}

func TestLocalBackgroundJob(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(ctx, "printf job-ok", access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view, err := m.JobStatusFor(ctx, id, access)
		if err != nil {
			t.Fatalf("job: %v", err)
		}
		if view.Status != "running" {
			if view.Status != "finished" || view.Output != "job-ok" {
				t.Fatalf("unexpected job: %+v", view)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job did not finish")
}

func TestLocalSession(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	res, err := m.ExecSession(ctx, "printf session-ok", "local-session", 5*time.Second, access)
	if err != nil {
		t.Fatalf("session exec: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "session-ok" {
		t.Fatalf("unexpected session result: %+v", res)
	}
	if err := m.CloseSession(ctx, "local-session", access); err != nil {
		t.Fatalf("close session: %v", err)
	}
}

func TestLocalSessionEnforcesWorkspaceQuota(t *testing.T) {
	m := newLocalTestManager(t)
	m.cfg.WorkspaceQuota = 16
	_, err := m.ExecSession(context.Background(), "head -c 64 /dev/zero > big.bin", "quota-session", 5*time.Second, SessionAccess{UserID: 1})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("err = %v, want ErrQuotaExceeded", err)
	}
}

func TestLocalBackgroundJobEnforcesWorkspaceQuota(t *testing.T) {
	m := newLocalTestManager(t)
	m.cfg.WorkspaceQuota = 16
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(context.Background(), "head -c 64 /dev/zero > big.bin", access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := m.ListJobsFor(context.Background(), access, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, job := range jobs {
			if job.ID != id || job.Status == "running" {
				continue
			}
			if job.Status != "failed" {
				t.Fatalf("job status = %q, want failed", job.Status)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job did not finish")
}

func TestKillLocalPIDMatchesSessionStdin(t *testing.T) {
	m := newLocalTestManager(t)
	dir := filepath.Join(m.runtimeRootDir(), "sessions", "stdin-match")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	stdin := filepath.Join(dir, "in")
	if err := os.WriteFile(stdin, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", `exec sleep 60 < "$0"`, stdin)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	killLocalPID(cmd.Process.Pid, "sessions/stdin-match")
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("process was not killed through its session stdin")
	}
}

func TestLocalSessionOutputCap(t *testing.T) {
	m := newLocalTestManager(t)
	res, err := m.ExecSession(context.Background(), "head -c 9000000 /dev/zero", "big", 5*time.Second, SessionAccess{UserID: 1})
	if err != nil {
		t.Fatalf("session exec: %v", err)
	}
	if !res.Truncated {
		t.Fatalf("expected truncated output, got %+v", res)
	}
}

func TestLocalRunCode(t *testing.T) {
	m := newLocalTestManager(t)
	res, err := m.RunCode(context.Background(), "sh", "printf run-code-ok", 5*time.Second)
	if err != nil {
		t.Fatalf("run_code: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "run-code-ok" {
		t.Fatalf("unexpected run_code result: %+v", res)
	}
}

func TestLocalSessionDoesNotConsumeStdin(t *testing.T) {
	m := newLocalTestManager(t)
	access := SessionAccess{UserID: 1}
	res, err := m.ExecSession(context.Background(), "cat", "stdin-session", 2*time.Second, access)
	if err != nil {
		t.Fatalf("session exec: %v", err)
	}
	if res.ExitCode != 0 || res.Stdout != "" {
		t.Fatalf("command unexpectedly read FIFO stdin: %+v", res)
	}
}

func TestLocalEnvironmentAllowlist(t *testing.T) {
	m := newLocalTestManager(t)
	t.Setenv("AT_REVIEW_SECRET", "must-not-leak")
	res, err := m.Exec(context.Background(), "env", 5*time.Second)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if strings.Contains(res.Stdout, "AT_REVIEW_SECRET") || strings.Contains(res.Stdout, "must-not-leak") {
		t.Fatalf("control process environment leaked: %s", res.Stdout)
	}
}

func TestLocalOutputLimit(t *testing.T) {
	m := newLocalTestManager(t)
	res, err := m.Exec(context.Background(), "head -c 4096 /dev/zero | tr '\\0' a", 5*time.Second)
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	if len(res.Stdout) > m.cfg.OutputLimit {
		t.Fatalf("stdout length %d exceeds limit %d", len(res.Stdout), m.cfg.OutputLimit)
	}
	if !res.Truncated {
		t.Fatal("expected truncated output")
	}
}

func TestLocalRuntimeDirRecovery(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	if _, err := m.Exec(ctx, "printf ok", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(m.runtimeRootDir(), "jobs")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(ctx, "printf recovered", 5*time.Second); err != nil {
		t.Fatalf("exec after runtime removal: %v", err)
	}
	if info, err := os.Stat(filepath.Join(m.runtimeRootDir(), "jobs")); err != nil || !info.IsDir() {
		t.Fatalf("jobs directory was not recreated: %v", err)
	}
}

func TestCloseSessionKillsLegacyPIDFile(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(ctx, "printf legacy", "legacy-pid", 5*time.Second, access); err != nil {
		t.Fatalf("session exec: %v", err)
	}
	raw, err := m.readRuntime("sessions/legacy-pid/shell.pid")
	if err != nil {
		t.Fatal(err)
	}
	pid, _, err := parsePIDGeneration(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a pid file written by an older version without a generation.
	if err := m.writeRuntime("sessions/legacy-pid/shell.pid", []byte(strconv.Itoa(pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = m.removeRuntime("sessions/legacy-pid/keep.pid")
	if err := m.CloseSession(ctx, "legacy-pid", access); err != nil {
		t.Fatalf("close legacy session: %v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("legacy shell %d survived close: %v", pid, err)
	}
}

func TestCleanupOrphanSessionsScansAfterPIDFilesDeleted(t *testing.T) {
	m1 := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	if _, err := m1.ExecSession(ctx, "printf orphan", "orphan-scan", 5*time.Second, access); err != nil {
		t.Fatalf("session exec: %v", err)
	}
	_ = m1.removeRuntime("sessions/orphan-scan/shell.pid")
	_ = m1.removeRuntime("sessions/orphan-scan/keep.pid")
	dir := filepath.Join(m1.runtimeRootDir(), "sessions", "orphan-scan")
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	m2 := &Manager{cfg: m1.cfg, store: m1.store, runtimeMode: "local", networkMode: "bridge"}
	if err := m2.CleanupOrphanSessions(ctx, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("live orphan session was removed after pid files vanished: %v", err)
	}
	if err := m2.CloseSession(ctx, "orphan-scan", SessionAccess{UserID: 1, Admin: true}); err != nil {
		t.Fatalf("close scanned orphan: %v", err)
	}
}

func TestLocalResetValidatesBeforeDestroyingState(t *testing.T) {
	m := newLocalTestManager(t)
	if _, err := m.Exec(context.Background(), "printf keep > keep.txt", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	m.cfg.SandboxMemory = "bogus"
	if err := m.Reset(context.Background(), true); err == nil {
		t.Fatal("expected reset to reject invalid memory")
	}
	if _, err := os.Stat(m.cfg.SandboxWorkspace + "/keep.txt"); err != nil {
		t.Fatalf("workspace was destroyed before validation: %v", err)
	}
}

func TestLocalEnsureNormalizesDockerMetadata(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.store.UpsertSandbox(&db.SandboxMeta{
		ID: DefaultID, Image: "docker-image", NetworkMode: "none",
		ContainerID: "docker-container-id", Status: "running", CreatedAt: time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := m.ensureLocal(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ContainerID != localID || meta.Image != "local" || meta.NetworkMode != m.Network() {
		t.Fatalf("metadata not normalized: %+v", meta)
	}
}

func TestLocalSessionRestartReplacesOldShell(t *testing.T) {
	m1 := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	if _, err := m1.ExecSession(ctx, "printf first", "restart-session", 5*time.Second, access); err != nil {
		t.Fatalf("first session exec: %v", err)
	}
	raw, err := m1.readRuntime("sessions/restart-session/shell.pid")
	if err != nil {
		t.Fatal(err)
	}
	oldPID, _, err := parsePIDGeneration(string(raw))
	if err != nil {
		t.Fatal(err)
	}

	m2 := &Manager{cfg: m1.cfg, store: m1.store, runtimeMode: "local", networkMode: "bridge"}
	if _, err := m2.ExecSession(ctx, "printf second", "restart-session", 5*time.Second, access); err != nil {
		t.Fatalf("second session exec: %v", err)
	}
	raw, err = m2.readRuntime("sessions/restart-session/shell.pid")
	if err != nil {
		t.Fatal(err)
	}
	newPID, _, err := parsePIDGeneration(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if newPID == oldPID {
		t.Fatalf("shell pid was reused: %d", newPID)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(oldPID, 0); errors.Is(err, syscall.ESRCH) {
			if err := m2.CloseSession(ctx, "restart-session", access); err != nil {
				t.Fatalf("close new session: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = m2.CloseSession(ctx, "restart-session", access)
	t.Fatalf("old shell %d survived restart", oldPID)
}

func TestSessionProcessScanUsesExactID(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "exec sleep 60")
	cmd.Env = append(os.Environ(), "AT_SESSION_ID=ab")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	alive, err := m.sessionProcessScan(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if alive {
		t.Fatal("session a matched process with AT_SESSION_ID=ab")
	}
	alive, err = m.sessionProcessScan(context.Background(), "ab")
	if err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Fatal("session ab did not match its process")
	}
}

func TestLocalBackgroundJobCleansBackgroundChildren(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(ctx, "sleep 60 >/dev/null 2>&1 &", access)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		view, err := m.JobStatusFor(ctx, id, access)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != "running" {
			time.Sleep(100 * time.Millisecond)
			alive, err := m.jobProcessAliveUncached(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if alive {
				t.Fatal("background child survived job completion")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("job did not finish")
}
