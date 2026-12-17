package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestConcurrentEditFilePreservesBothEdits(t *testing.T) {
	m := newLocalTestManager(t)
	x := strings.Repeat("x", 2048)
	y := strings.Repeat("y", 2048)
	if err := m.WriteFile("edit.txt", x+"\n"+y); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var old, repl string
			if i == 0 {
				old, repl = x, x+"-one"
			} else {
				old, repl = y, y+"-two"
			}
			_, err := m.EditFile("edit.txt", old, repl, false)
			errs <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent edit failed: %v", err)
		}
	}
	got, _, _, err := m.ReadFile("edit.txt", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "-one") || !strings.Contains(got, "-two") {
		t.Fatalf("lost a concurrent edit: %.20q ... %.20q", got[:20], got[len(got)-20:])
	}
}

func TestWorkspacePathLocksCanonicalizeInternalSymlinks(t *testing.T) {
	m := newLocalTestManager(t)
	if err := os.MkdirAll(filepath.Join(m.cfg.SandboxWorkspace, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(m.cfg.SandboxWorkspace, "alias")); err != nil {
		t.Fatal(err)
	}
	if a, b := m.workspacePathLockIndex("real/f"), m.workspacePathLockIndex("alias/f"); a != b {
		t.Fatalf("symlink alias lock index = %d, real = %d", b, a)
	}
}

func TestLocalRuntimeTmpPermissionsStayPrivate(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.WriteFile("a.txt", "x"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(m.runtimeRootDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o750 || info.Mode()&os.ModeSetgid != 0 {
		t.Fatalf("runtime/tmp mode = %v, want 0750", info.Mode())
	}
}

func TestLocalSessionTimeoutEnforcesWorkspaceQuota(t *testing.T) {
	m := newLocalTestManager(t)
	m.cfg.WorkspaceQuota = 16
	_, err := m.ExecSession(context.Background(), "head -c 64 /dev/zero > big.bin; sleep 5", "quota-timeout", 250*time.Millisecond, SessionAccess{UserID: 1})
	if !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("ExecSession error = %v, want ErrQuotaExceeded", err)
	}
}

func TestLocalSessionPeriodicQuotaKillsOverLimitSession(t *testing.T) {
	m := newLocalTestManager(t)
	access := SessionAccess{UserID: 1}
	result := make(chan error, 1)
	go func() {
		_, err := m.ExecSession(context.Background(), "sleep 10", "quota-periodic", 5*time.Second, access)
		result <- err
	}()
	outPath := filepath.Join(m.runtimeRootDir(), "sessions", "quota-periodic", "out")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(outPath); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	f, err := os.OpenFile(outPath, os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open session out: %v", err)
	}
	if err := f.Truncate(maxSessionStorageBytes + 1); err != nil {
		f.Close()
		t.Fatalf("truncate session out: %v", err)
	}
	f.Close()
	select {
	case err := <-result:
		if !errors.Is(err, ErrQuotaExceeded) {
			t.Fatalf("ExecSession error = %v, want ErrQuotaExceeded", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("ExecSession did not enforce session runtime quota while running")
	}
	_ = m.CloseSession(context.Background(), "quota-periodic", SessionAccess{Admin: true})
}

func TestFinalizeJobEnforcesJobsStorageQuota(t *testing.T) {
	m := newLocalTestManager(t)
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(context.Background(), "sleep 2", access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	logPath := filepath.Join(m.runtimeRootDir(), "jobs", id+".log")
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(maxJobsStoragePerUser + 1); err != nil {
		f.Close()
		t.Fatal(err)
	}
	f.Close()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		view, err := m.JobStatusFor(context.Background(), id, access)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status == "running" {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if view.Status != "failed" {
			t.Fatalf("job status = %q, want failed after jobs quota violation", view.Status)
		}
		if _, err := os.Lstat(logPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversized job log was not removed: %v", err)
		}
		return
	}
	t.Fatal("job did not finalize")
}

func TestFinalizeJobKillJobResetDoNotDeadlock(t *testing.T) {
	m := newLocalTestManager(t)
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(context.Background(), "sleep 3", access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 3)
	go func() {
		m.finalizeJob(context.Background(), job, "finished", 0, time.Now().Unix())
		done <- struct{}{}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.JobKillFor(ctx, id, access)
		done <- struct{}{}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.Reset(ctx, false)
		done <- struct{}{}
	}()
	for i := 0; i < 3; i++ {
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Fatalf("finalizeJob/killJob/Reset deadlocked (completed %d/3)", i)
		}
	}
}

func TestCloseSessionConcurrentResetNoDeadlock(t *testing.T) {
	m := newLocalTestManager(t)
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(context.Background(), "true", "close-race", 5*time.Second, access); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 2)
	go func() {
		_ = m.CloseSession(context.Background(), "close-race", access)
		done <- struct{}{}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = m.Reset(ctx, false)
		done <- struct{}{}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-done:
		case <-time.After(8 * time.Second):
			t.Fatalf("CloseSession/Reset deadlocked (completed %d/2)", i)
		}
	}
}

func TestExecSubreaperSignalKillsEscapedDescendant(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	m := newLocalTestManager(t)
	pidFile := filepath.Join(m.cfg.SandboxWorkspace, "subreaper-escape.pid")
	inner := fmt.Sprintf("echo $$ > %s; exec sleep 60", shellQuote(pidFile))
	command := fmt.Sprintf("env -i setsid sh -c %s >/dev/null 2>&1 & sleep 60", shellQuote(inner))
	cmd := exec.Command("python3", "-c", execSubreaperScript, command, "30")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		<-waited
	}()
	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(pidFile)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if pid <= 0 {
		t.Fatal("escaped descendant did not start")
	}
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-waited:
		waited <- nil
	case <-time.After(4 * time.Second):
		t.Fatal("exec subreaper did not exit after SIGTERM")
	}
	if !waitProcessGone(pid, 3*time.Second) {
		t.Fatalf("env -i setsid descendant %d survived supervisor cancellation", pid)
	}
}

func TestExecSubreaperProtectsSupervisorFromCommandKill(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root capabilities for uid separation")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	command := `exec bash -c 'if kill -9 "$PPID" 2>/dev/null; then echo kill-worked; else echo kill-blocked; fi'`
	out, err := exec.Command("python3", "-c", execSubreaperScript, command, "5").CombinedOutput()
	if err != nil {
		t.Fatalf("subreaper command failed: %v: %s", err, out)
	}
	if !strings.Contains(string(out), "kill-blocked") {
		t.Fatalf("command could signal its supervisor: %q", out)
	}
}
