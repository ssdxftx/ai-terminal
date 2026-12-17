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
	"testing"
	"time"
)

func TestConcurrentBeginUserLifecycleWaitsForBarrier(t *testing.T) {
	m := newLocalTestManager(t)
	releaseReader, err := m.beginUserOperation(77)
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan func(), 1)
	go func() { first <- m.BeginUserLifecycle(77) }()
	deadline := time.Now().Add(2 * time.Second)
	for !m.UserLifecycleBlocked(77) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !m.UserLifecycleBlocked(77) {
		t.Fatal("first lifecycle caller did not block new operations")
	}
	second := make(chan func(), 1)
	go func() { second <- m.BeginUserLifecycle(77) }()
	select {
	case <-second:
		t.Fatal("second lifecycle caller returned before the drain barrier")
	case <-time.After(100 * time.Millisecond):
	}
	releaseReader()
	select {
	case release := <-first:
		defer release()
	case <-time.After(2 * time.Second):
		t.Fatal("first lifecycle caller did not acquire the barrier")
	}
	select {
	case release := <-second:
		defer release()
	case <-time.After(2 * time.Second):
		t.Fatal("second lifecycle caller did not observe the shared barrier")
	}
}

func TestExecInvalidatesWorkspaceQuotaCache(t *testing.T) {
	m := newLocalTestManager(t)
	m.cfg.WorkspaceQuota = 1024
	if err := m.WriteFile("seed.txt", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Exec(context.Background(), "head -c 4096 /dev/zero > big.bin", 5*time.Second); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Exec error = %v, want ErrQuotaExceeded", err)
	}
}

func TestLocalJobEnvISetsidEscapeIsKilled(t *testing.T) {
	m := newLocalTestManager(t)
	envPath, err := exec.LookPath("env")
	if err != nil {
		t.Skip("env not available")
	}
	setsidPath, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid not available")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	pidFile := filepath.Join(m.cfg.SandboxWorkspace, "escape-job.pid")
	inner := fmt.Sprintf("echo $$ > %s; exec %s 60", shellQuote(pidFile), shellQuote(sleepPath))
	command := fmt.Sprintf("%s -i %s %s -c %s >/dev/null 2>&1 & i=0; while [ ! -s %s ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; echo started",
		shellQuote(envPath), shellQuote(setsidPath), shellQuote(shPath), shellQuote(inner), shellQuote(pidFile))
	access := JobAccess{UserID: 1}
	id, err := m.StartBackground(context.Background(), command, access)
	if err != nil {
		t.Fatalf("start job: %v", err)
	}
	var raw []byte
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		raw, err = os.ReadFile(pidFile)
		if err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("pid = %q: %v", raw, err)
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
	if !waitProcessGone(pid, 5*time.Second) {
		_ = os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "escaped-job.pid"), []byte(strconv.Itoa(pid)), 0o600)
		t.Fatalf("env-i setsid job descendant %d survived", pid)
	}
}

func TestLocalSessionEnvISetsidEscapeIsKilled(t *testing.T) {
	m := newLocalTestManager(t)
	envPath, err := exec.LookPath("env")
	if err != nil {
		t.Skip("env not available")
	}
	setsidPath, err := exec.LookPath("setsid")
	if err != nil {
		t.Skip("setsid not available")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available")
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not available")
	}
	pidFile := filepath.Join(m.cfg.SandboxWorkspace, "escape-session.pid")
	inner := fmt.Sprintf("echo $$ > %s; exec %s 60", shellQuote(pidFile), shellQuote(sleepPath))
	command := fmt.Sprintf("%s -i %s %s -c %s >/dev/null 2>&1 & i=0; while [ ! -s %s ] && [ $i -lt 200 ]; do sleep 0.01; i=$((i+1)); done; echo started",
		shellQuote(envPath), shellQuote(setsidPath), shellQuote(shPath), shellQuote(inner), shellQuote(pidFile))
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(context.Background(), command, "escape-session", 5*time.Second, access); err != nil {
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
	if err := m.CloseSession(context.Background(), "escape-session", access); err != nil {
		t.Fatalf("close session: %v", err)
	}
	if !waitProcessGone(pid, 5*time.Second) {
		_ = os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "escaped-session.pid"), []byte(strconv.Itoa(pid)), 0o600)
		t.Fatalf("env-i setsid session descendant %d survived", pid)
	}
}

func TestOpenDirRootHelpersUseAnchoredRoot(t *testing.T) {
	m := newLocalTestManager(t)
	dir := filepath.Join(m.cfg.SandboxWorkspace, "site")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := m.OpenDirRoot("site")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, _, err := OpenRegularFile(root, "a.txt")
	if err != nil {
		t.Fatalf("OpenRegularFile on OpenDirRoot: %v", err)
	}
	f.Close()
}

func TestListDirFollowsInternalDirectorySymlinkConsistently(t *testing.T) {
	m := newLocalTestManager(t)
	if err := os.MkdirAll(filepath.Join(m.cfg.SandboxWorkspace, "site"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "site", "a.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("site", filepath.Join(m.cfg.SandboxWorkspace, "link")); err != nil {
		t.Fatal(err)
	}
	entries, _, err := m.ListDir("link")
	if err != nil {
		t.Fatalf("ListDir(link): %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("ListDir(link) = %+v", entries)
	}
}

func TestSearchExplicitGitRootIsNotSkipped(t *testing.T) {
	m := newLocalTestManager(t)
	if err := os.MkdirAll(filepath.Join(m.cfg.SandboxWorkspace, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, ".git", "config"), []byte("repositoryformatversion = 0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hits, _, err := m.Search(context.Background(), ".git", "repositoryformatversion", "", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 {
		t.Fatalf("explicit .git search hits = %d, want 1", len(hits))
	}
	hits, _, err = m.Search(context.Background(), ".", "repositoryformatversion", "", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("root search should skip .git, got %d hits", len(hits))
	}
}
