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
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func TestExecKillScriptKillsTokenInCmdlineWithoutEnvironment(t *testing.T) {
	token, err := randomToken(8)
	if err != nil {
		t.Fatal(err)
	}
	childFile := filepath.Join(t.TempDir(), "child.pid")
	inner := fmt.Sprintf("sleep 30 & echo $! > %s; wait", shellQuote(childFile))
	cmd := exec.Command("sh", "-c", inner, token)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-waited
	})
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(childFile)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child process did not start")
	}
	out, err := exec.Command("sh", "-c", execKillTokenScript(token)).CombinedOutput()
	if err != nil {
		t.Fatalf("cleanup script failed: %v: %s", err, out)
	}
	if !waitProcessGone(cmd.Process.Pid, 2*time.Second) {
		t.Fatalf("token-matching process %d survived", cmd.Process.Pid)
	}
	if !waitProcessGone(childPID, 2*time.Second) {
		t.Fatalf("descendant %d survived", childPID)
	}
}

func TestSessionDoesNotExecuteWritableStartScript(t *testing.T) {
	m := newLocalTestManager(t)
	dir := filepath.Join(m.runtimeRootDir(), "sessions", "round25-start")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(m.cfg.SandboxWorkspace, "start-script-ran")
	if err := os.WriteFile(filepath.Join(dir, "owner"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "start.sh"), []byte("#!/bin/sh\ntouch "+shellQuote(marker)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExecSession(context.Background(), "printf safe", "round25-start", 5*time.Second, SessionAccess{UserID: 1}); err != nil {
		t.Fatalf("ExecSession: %v", err)
	}
	_ = m.CloseSession(context.Background(), "round25-start", SessionAccess{Admin: true})
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("writable start.sh was executed: %v", err)
	}
}

func TestExecForegroundReclaimsJobsQuota(t *testing.T) {
	if _, err := exec.LookPath("truncate"); err != nil {
		t.Skip("truncate not available")
	}
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.runtimeRootDir(), "jobs", "victim-job.log")
	command := fmt.Sprintf("truncate -s %d %s", maxJobsStorageUnattributed+1, shellQuote(path))
	if _, err := m.Exec(context.Background(), command, 5*time.Second); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("Exec error = %v, want ErrQuotaExceeded", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("over-quota jobs file was not removed: %v", err)
	}
}

func TestRuntimeQuotaReclaimsJobsWithoutRunningJob(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.runtimeRootDir(), "jobs", "unattributed.log")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxJobsStorageUnattributed+1); err != nil {
		t.Fatal(err)
	}
	m.enforceRuntimeStorageQuota(context.Background())
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("unattributed jobs file survived reconciler: %v", err)
	}
}

func TestFinalizeJobIgnoresFakeVictimFile(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	uid := int64(7)
	id := "round25victim"
	if err := m.store.CreateJob(id, DefaultID, "true", time.Now().Unix(), db.JobOwner{UserID: &uid}); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(m.runtimeRootDir(), "jobs", id+".log")
	if err := os.WriteFile(fake, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(fake, maxJobsStoragePerUser+1); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if !m.finalizeJob(context.Background(), job, "finished", 0, time.Now().Unix()) {
		t.Fatal("finalizeJob did not finalize the job")
	}
	view, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if view.Status != "finished" {
		t.Fatalf("victim job status = %q, want finished", view.Status)
	}
}

func TestSessionQuotaReclaimKeepsInnocentSessions(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	if _, err := m.ExecSession(ctx, "true", "innocent", 5*time.Second, SessionAccess{UserID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExecSession(ctx, "true", "noisy", 5*time.Second, SessionAccess{UserID: 2}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.CloseSession(context.Background(), "innocent", SessionAccess{Admin: true})
		_ = m.CloseSession(context.Background(), "noisy", SessionAccess{Admin: true})
	})
	out := filepath.Join(m.runtimeRootDir(), "sessions", "noisy", "out")
	if err := os.Truncate(out, maxSessionStorageBytes+1); err != nil {
		t.Fatal(err)
	}
	m.enforceRuntimeStorageQuota(ctx)
	for _, id := range []string{"innocent", "noisy"} {
		if _, err := m.ExecSession(ctx, "printf ok", id, 5*time.Second, SessionAccess{Admin: true}); err != nil {
			t.Fatalf("session %s was disrupted by quota reclaim: %v", id, err)
		}
	}
}

func TestSessionOverLimitFilesReclaimedBeforeNextCall(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(ctx, "true", "own-over", 5*time.Second, access); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = m.CloseSession(context.Background(), "own-over", SessionAccess{Admin: true})
	})
	big := filepath.Join(m.runtimeRootDir(), "sessions", "own-over", "big.bin")
	if err := os.WriteFile(big, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(big, maxSessionStorageBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ExecSession(ctx, "sleep 3", "own-over", 4*time.Second, access); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("ExecSession error = %v, want ErrQuotaExceeded", err)
	}
	if _, err := os.Lstat(big); !os.IsNotExist(err) {
		t.Fatalf("oversized session file still present: %v", err)
	}
	if _, err := m.ExecSession(ctx, "printf recovered", "own-over", 5*time.Second, access); err != nil {
		t.Fatalf("session did not recover after quota cleanup: %v", err)
	}
}

func TestContainerMountsRejectExtraAndNestedMounts(t *testing.T) {
	m := newTestManager(t)
	base := []container.MountPoint{
		{Type: mount.TypeBind, Source: m.cfg.SandboxWorkspace, Destination: "/workspace", RW: true},
		{Type: mount.TypeBind, Source: filepath.Join(m.runtimeRootDir(), "jobs"), Destination: runtimeContainerDir + "/jobs", RW: true},
		{Type: mount.TypeBind, Source: filepath.Join(m.runtimeRootDir(), "sessions"), Destination: runtimeContainerDir + "/sessions", RW: true},
		{Type: mount.TypeTmpfs, Destination: "/tmp", RW: true},
	}
	if err := m.containerMountsError(&container.InspectResponse{Mounts: base}); err != nil {
		t.Fatalf("valid mounts rejected: %v", err)
	}
	extra := append(append([]container.MountPoint{}, base...), container.MountPoint{Type: mount.TypeVolume, Destination: "/var/tmp", RW: true})
	if err := m.containerMountsError(&container.InspectResponse{Mounts: extra}); err == nil {
		t.Fatal("extra volume mount was accepted")
	}
	nested := append(append([]container.MountPoint{}, base...), container.MountPoint{Type: mount.TypeVolume, Destination: runtimeContainerDir + "/jobs/nested", RW: true})
	if err := m.containerMountsError(&container.InspectResponse{Mounts: nested}); err == nil {
		t.Fatal("nested runtime mount was accepted")
	}
	badType := append([]container.MountPoint{}, base...)
	badType[0].Type = mount.TypeVolume
	if err := m.containerMountsError(&container.InspectResponse{Mounts: badType}); err == nil {
		t.Fatal("non-bind workspace mount was accepted")
	}
	badRW := append([]container.MountPoint{}, base...)
	badRW[0].RW = false
	if err := m.containerMountsError(&container.InspectResponse{Mounts: badRW}); err == nil {
		t.Fatal("read-only workspace mount was accepted")
	}
	missing := []container.MountPoint{base[0], base[1]}
	if err := m.containerMountsError(&container.InspectResponse{Mounts: missing}); err == nil {
		t.Fatal("missing runtime mount was accepted")
	}
}

func TestSupervisorHardeningFailsClosed(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	cmd := exec.Command("python3", "-c", supervisorLoopScript, "true")
	cmd.Env = append(os.Environ(), "AT_SUPERVISOR_REQUIRE_HARDENING=1")
	if os.Geteuid() == 0 {
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
	}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 111 {
		t.Fatalf("hardening failure exit = %v, output=%q", err, out)
	}
}

func TestExecWrapperRequiresPython(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	cmd := exec.Command("sh", "-c", execSubreaperWrapper)
	cmd.Env = []string{
		"PATH=/nonexistent",
		"HOME=/tmp",
		"AT_EXEC_PY=x",
		"AT_EXEC_COMMAND=echo ran > " + shellQuote(marker),
		"AT_EXEC_SECS=5",
		"AT_EXEC_TOKEN=abc",
	}
	if err := cmd.Run(); err == nil {
		t.Fatal("exec wrapper succeeded without python3")
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatalf("command ran without python3: %v", err)
	}
}

func TestResetWithDeadlineCancelsLongExec(t *testing.T) {
	m := newLocalTestManager(t)
	marker := filepath.Join(m.cfg.SandboxWorkspace, "long-started")
	done := make(chan struct{})
	go func() {
		_, _ = m.Exec(context.Background(), "touch "+shellQuote(marker)+"; sleep 30", 60*time.Second)
		close(done)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("long command did not start")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if err := m.Reset(ctx, false); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Reset took %v", elapsed)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("long Exec did not stop")
	}
}

func TestMkdirAllBeneathPreservesExistingModes(t *testing.T) {
	m := newLocalTestManager(t)
	root := m.cfg.SandboxWorkspace
	type dirCase struct {
		name string
		mode os.FileMode
	}
	cases := []dirCase{
		{"priv", 0o700},
		{"ro", 0o555},
		{"sticky", 0o777 | os.ModeSticky},
		{"sg", 0o750 | os.ModeSetgid},
	}
	for _, c := range cases {
		if err := os.MkdirAll(filepath.Join(root, c.name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(root, c.name), c.mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("priv", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteFile("priv/a.txt", "a"); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteFile("alias/b.txt", "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.MoveFile("priv/a.txt", "sticky/c.txt"); err != nil {
		t.Fatal(err)
	}
	if err := m.MoveFile("priv/b.txt", "sg/d.txt"); err != nil {
		t.Fatal(err)
	}
	if err := mkdirAllBeneath(root, "ro", 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		info, err := os.Lstat(filepath.Join(root, c.name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != c.mode.Perm() || info.Mode()&(os.ModeSetgid|os.ModeSticky) != c.mode&(os.ModeSetgid|os.ModeSticky) {
			t.Fatalf("directory %s mode = %v, want %v", c.name, info.Mode(), c.mode)
		}
	}
}

func TestAccessPolicyRotationInvalidatesOldLinksAfterReEnable(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := &Manager{store: store}
	exp, sig, err := m.SignTransfer("down", "file.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := m.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccessPolicy(false, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccessPolicy(true, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.VerifyTransfer("down", "file.txt", exp, sig); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("old transfer signature error = %v, want ErrSignatureInvalid", err)
	}
	if _, _, err := m.VerifySite(token); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("old site token error = %v, want ErrSignatureInvalid", err)
	}
	if exp, sig, err = m.SignTransfer("down", "file.txt", time.Minute); err != nil {
		t.Fatal(err)
	} else if err := m.VerifyTransfer("down", "file.txt", exp, sig); err != nil {
		t.Fatalf("new signature rejected: %v", err)
	}
}

func TestEditFilePreservesSpecialModeBits(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.WriteFile("script.sh", "hello"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(m.cfg.SandboxWorkspace, "script.sh")
	if err := os.Chmod(path, 0o6755|os.ModeSetuid|os.ModeSetgid); err != nil {
		t.Skipf("chmod special bits unavailable: %v", err)
	}
	if _, err := m.EditFile("script.sh", "hello", "bye", false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 || info.Mode()&os.ModeSetuid == 0 || info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("mode after edit = %v, want 6755", info.Mode())
	}
}

func TestCleanupStaleSessionOwners(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.store.SetSessionOwner("ghost-owner", 1); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntime("sessions/present/owner", []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.store.SetSessionOwner("present", 1); err != nil {
		t.Fatal(err)
	}
	m.cleanupStaleSessionOwners(context.Background(), time.Now().Add(time.Hour))
	if _, err := m.store.GetSessionOwner("ghost-owner"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("stale owner row err = %v, want ErrNotFound", err)
	}
	if _, err := m.store.GetSessionOwner("present"); err != nil {
		t.Fatalf("owner row with runtime directory was removed: %v", err)
	}
}

func TestJobsStorageUsageRequiresMatchingInode(t *testing.T) {
	m := newLocalTestManager(t)
	uid := int64(1)
	id := "inode-job"
	if err := m.store.CreateJob(id, DefaultID, "true", time.Now().Unix(), db.JobOwner{UserID: &uid}); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareJobRuntimeFiles(id, []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	_, _, actual, err := m.jobsStorageUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if actual[id] == 0 {
		t.Fatal("legitimate job files were not attributed")
	}
	replacement := filepath.Join(m.runtimeRootDir(), "jobs", id+".log")
	if err := os.Remove(replacement); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(replacement, make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.store.SetJobRuntimeFile(id, ".log", 1, 1); err != nil {
		t.Fatal(err)
	}
	total, unattributed, actual, err := m.jobsStorageUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if actual[id] >= 4096 {
		t.Fatalf("replacement inode was attributed to job: actual=%d", actual[id])
	}
	if total < 4096 || unattributed < 4096 {
		t.Fatalf("replacement was not unattributed: total=%d unattributed=%d", total, unattributed)
	}
}

func TestDeleteUserJobsRemovesRuntimeAndRows(t *testing.T) {
	m := newLocalTestManager(t)
	uid := int64(42)
	id := "delete-user-job"
	if err := m.store.CreateJob(id, DefaultID, "true", time.Now().Unix(), db.JobOwner{UserID: &uid}); err != nil {
		t.Fatal(err)
	}
	if err := m.prepareJobRuntimeFiles(id, []byte("#!/bin/sh\n")); err != nil {
		t.Fatal(err)
	}
	if err := m.DeleteUserJobs(context.Background(), uid); err != nil {
		t.Fatalf("DeleteUserJobs: %v", err)
	}
	if _, err := m.store.GetJob(id); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("job row err = %v, want ErrNotFound", err)
	}
	if _, err := os.Lstat(filepath.Join(m.runtimeRootDir(), "jobs", id+".sh")); !os.IsNotExist(err) {
		t.Fatalf("job file survived deletion: %v", err)
	}
}

func TestLocalProcessTreeIncludesDescendants(t *testing.T) {
	marker := "round25-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	childFile := filepath.Join(t.TempDir(), "desc.pid")
	cmd := exec.Command("sh", "-c", fmt.Sprintf("sleep 30 & echo $! > %s; wait", shellQuote(childFile)), marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-waited
	})
	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(childFile)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if childPID > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("child process did not start")
	}
	pids := scanLocalProcesses(func(pid int) bool {
		return strings.Contains(readProcArgs(fmt.Sprintf("/proc/%d/cmdline", pid)), marker)
	})
	found := false
	for _, pid := range pids {
		if pid == childPID {
			found = true
		}
	}
	_ = killLocalPIDs(pids)
	if !found {
		t.Fatalf("descendant %d not included in process tree %v", childPID, pids)
	}
}
