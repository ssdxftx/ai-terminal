package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
