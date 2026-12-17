package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func processGone(pid int) bool {
	if pid <= 0 {
		return true
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return true
	}
	return len(b) == 0
}

func waitProcessGone(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if processGone(pid) {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return processGone(pid)
}

func TestEditFilePreservesModeAndOwner(t *testing.T) {
	m := newLocalTestManager(t)
	path := filepath.Join(m.cfg.SandboxWorkspace, "script.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EditFile("script.sh", "old", "new", false); err != nil {
		t.Fatalf("edit: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode after edit = %o, want 0755", info.Mode().Perm())
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EditFile("script.sh", "new", "newer", false); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("private mode after edit = %o, want 0600", info.Mode().Perm())
	}
}

type slowChunkReader struct {
	remaining int
}

func (r *slowChunkReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		return 0, io.EOF
	}
	r.remaining--
	time.Sleep(5 * time.Millisecond)
	if len(p) > 0 {
		p[0] = 'x'
		return 1, nil
	}
	return 0, nil
}

func TestWriteFileHonorsContextCancellation(t *testing.T) {
	m := newLocalTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err := m.WriteFileFromContext(ctx, "cancel.bin", &slowChunkReader{remaining: 100}, 1<<20)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(filepath.Join(m.cfg.SandboxWorkspace, "cancel.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("partial file was published: %v", statErr)
	}
}

func TestUserLifecycleBlocksAdministratorResources(t *testing.T) {
	m := newLocalTestManager(t)
	release := m.BeginUserLifecycle(9)
	defer release()
	if _, err := m.ExecSession(context.Background(), "true", "admin-session", time.Second, SessionAccess{UserID: 9, Admin: true}); !errors.Is(err, ErrUserLifecycle) {
		t.Fatalf("admin session err = %v, want ErrUserLifecycle", err)
	}
	if _, err := m.StartBackground(context.Background(), "true", JobAccess{UserID: 9, Admin: true}); !errors.Is(err, ErrUserLifecycle) {
		t.Fatalf("admin job err = %v, want ErrUserLifecycle", err)
	}
}

func TestBeginUserLifecycleWaitsForInFlightOperation(t *testing.T) {
	m := newLocalTestManager(t)
	releaseOp, err := m.beginUserOperation(11)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan func(), 1)
	go func() { done <- m.BeginUserLifecycle(11) }()
	select {
	case <-done:
		t.Fatal("lifecycle barrier did not wait for in-flight operation")
	case <-time.After(50 * time.Millisecond):
	}
	releaseOp()
	var releaseLifecycle func()
	select {
	case releaseLifecycle = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lifecycle barrier did not complete after operation released")
	}
	releaseLifecycle()
}

func TestKillSessionRemovesSetsidDescendant(t *testing.T) {
	m := newLocalTestManager(t)
	pidFile := filepath.Join(m.cfg.SandboxWorkspace, "session-child.pid")
	inner := fmt.Sprintf("echo $$ > %s; exec sleep 30", shellQuote(pidFile))
	cmd := fmt.Sprintf("setsid sh -c %s >/dev/null 2>&1 & sleep 0.2", shellQuote(inner))
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(context.Background(), cmd, "setsid-session", 3*time.Second, access); err != nil {
		t.Fatalf("exec session: %v", err)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("pid = %q: %v", raw, err)
	}
	if err := m.CloseSession(context.Background(), "setsid-session", access); err != nil {
		t.Fatalf("close session: %v", err)
	}
	if !waitProcessGone(pid, 3*time.Second) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("setsid session descendant %d survived close", pid)
	}
}

func TestJobCompletionRemovesSetsidDescendant(t *testing.T) {
	m := newLocalTestManager(t)
	pidFile := filepath.Join(m.cfg.SandboxWorkspace, "job-child.pid")
	inner := fmt.Sprintf("echo $$ > %s; exec sleep 30", shellQuote(pidFile))
	command := fmt.Sprintf("setsid sh -c %s >/dev/null 2>&1 & i=0; while [ ! -s %s ] && [ $i -lt 100 ]; do sleep 0.01; i=$((i+1)); done; echo started", shellQuote(inner), shellQuote(pidFile))
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(context.Background(), command, access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		view, err := m.JobStatusFor(context.Background(), id, access)
		if err != nil {
			t.Fatal(err)
		}
		if view.Status != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("pid = %q: %v", raw, err)
	}
	if !waitProcessGone(pid, 3*time.Second) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("setsid job descendant %d survived completion", pid)
	}
}

func TestKillLocalPIDMissingProcessReturnsImmediately(t *testing.T) {
	start := time.Now()
	killLocalPID(9_999_999, "sessions/none")
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("missing pid probe took %v", elapsed)
	}
}

func TestPrepareLocalDirsDoesNotFollowSymlinkToChmod(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root required for local directory preparation")
	}
	m := newLocalTestManager(t)
	m.localUID, m.localGID = 65534, 65534
	outside := t.TempDir()
	if err := os.Chmod(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareLocalDirs(); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	info, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("symlink target mode changed to %o", info.Mode().Perm())
	}
	jobsInfo, err := os.Stat(filepath.Join(m.runtimeRootDir(), "jobs"))
	if err != nil {
		t.Fatal(err)
	}
	st, ok := jobsInfo.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != 0 {
		t.Fatalf("jobs control directory owner = %+v, want root", jobsInfo.Sys())
	}
}

func TestWipeRuntimeRemovesUnknownRootEntries(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	stray := filepath.Join(m.runtimeRootDir(), "stray")
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.wipeRuntime(context.Background()); err != nil {
		t.Fatalf("wipe: %v", err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("stray runtime entry survived wipe: %v", err)
	}
}

func TestKillUserJobsSkipsTerminalRows(t *testing.T) {
	m := newTestManager(t)
	uid := int64(9)
	owner := db.JobOwner{UserID: &uid}
	if err := m.store.CreateJob("finished-job", DefaultID, "true", time.Now().Unix(), owner); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.SetJobFinished("finished-job", "finished", 0, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if err := m.KillUserJobs(context.Background(), uid); err != nil {
		t.Fatalf("terminal-only kill attempted process scan: %v", err)
	}
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("cannot inspect open fds: %v", err)
	}
	return len(entries)
}

func TestSessionOutReplacementDoesNotLeakFDs(t *testing.T) {
	m := newLocalTestManager(t)
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(context.Background(), "printf seed", "leak-fd", 3*time.Second, access); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	base := countOpenFDs(t)
	outPath := filepath.Join(m.runtimeRootDir(), "sessions", "leak-fd", "out")
	command := fmt.Sprintf(`out=%s; i=0; while [ "$i" -lt 25 ]; do rm -f "$out"; : > "$out"; i=$((i+1)); sleep 0.01; done; sleep 0.3`, shellQuote(outPath))
	_, _ = m.ExecSession(context.Background(), command, "leak-fd", 400*time.Millisecond, access)
	after := countOpenFDs(t)
	_ = m.CloseSession(context.Background(), "leak-fd", access)
	if after-base > 4 {
		t.Fatalf("open fds grew from %d to %d after replacing session out", base, after)
	}
}

func TestExecKillTokenScriptValidatesEnvironmentToken(t *testing.T) {
	script := execKillTokenScript("abc123")
	if !strings.Contains(script, "AT_EXEC_TOKEN=abc123") || !strings.Contains(script, "grep -Fqx") {
		t.Fatalf("kill script does not validate the exec token: %s", script)
	}
	if strings.Contains(script, "/tmp/.at-exec-") {
		t.Fatal("kill script still depends on sandbox-writable pid files")
	}
}

func TestOpenDirRootUsesAnchoredDirectory(t *testing.T) {
	m := newLocalTestManager(t)
	if err := os.MkdirAll(filepath.Join(m.cfg.SandboxWorkspace, "site"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "site", "a.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := m.OpenDirRoot("site")
	if err != nil {
		t.Fatalf("open dir root: %v", err)
	}
	defer root.Close()
	f, err := root.Open("a.txt")
	if err != nil {
		t.Fatalf("open inside root: %v", err)
	}
	f.Close()
	if err := os.Symlink("..", filepath.Join(m.cfg.SandboxWorkspace, "site", "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.OpenDirRoot("site/escape"); err == nil {
		t.Fatal("OpenDirRoot followed a symlink path")
	}
}
