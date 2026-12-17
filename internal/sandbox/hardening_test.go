package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func mkfifo(t *testing.T, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(name, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runWithTimeout(t *testing.T, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("operation blocked on a special file")
		return nil
	}
}

func TestReadRuntimeRejectsFIFO(t *testing.T) {
	m := newTestManager(t)
	mkfifo(t, filepath.Join(m.runtimeRootDir(), "jobs", "pipe.exit"))
	err := runWithTimeout(t, func() error {
		_, err := m.readRuntime("jobs/pipe.exit")
		return err
	})
	if !errors.Is(err, ErrNotRegular) {
		t.Fatalf("err = %v, want ErrNotRegular", err)
	}
}

func TestReadRuntimeRejectsOversizeFile(t *testing.T) {
	m := newTestManager(t)
	if err := m.writeRuntime("jobs/big.exit", []byte(strings.Repeat("x", maxRuntimeReadBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.readRuntime("jobs/big.exit"); !errors.Is(err, ErrFileTooBig) {
		t.Fatalf("err = %v, want ErrFileTooBig", err)
	}
}

func TestWriteRuntimeReplacesFIFOWithoutBlocking(t *testing.T) {
	m := newTestManager(t)
	name := filepath.Join(m.runtimeRootDir(), "sessions", "s1", "start.sh")
	mkfifo(t, name)
	err := runWithTimeout(t, func() error {
		return m.writeRuntime("sessions/s1/start.sh", []byte("#!/bin/sh\n"), 0o755)
	})
	if err != nil {
		t.Fatalf("write runtime: %v", err)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "#!/bin/sh\n" {
		t.Fatalf("content = %q", data)
	}
}

func TestWorkspaceOpenRejectsFIFO(t *testing.T) {
	m := newTestManager(t)
	mkfifo(t, filepath.Join(m.cfg.SandboxWorkspace, "pipe.txt"))
	err := runWithTimeout(t, func() error {
		_, _, err := m.Open("pipe.txt")
		return err
	})
	if !errors.Is(err, ErrNotRegular) {
		t.Fatalf("err = %v, want ErrNotRegular", err)
	}
}

func TestListDirRejectsFIFO(t *testing.T) {
	m := newTestManager(t)
	mkfifo(t, filepath.Join(m.cfg.SandboxWorkspace, "pipe"))
	err := runWithTimeout(t, func() error {
		_, _, err := m.ListDir("pipe")
		return err
	})
	if err == nil {
		t.Fatal("expected FIFO directory listing to fail")
	}
}

func TestReadTailRuntimeRejectsFIFO(t *testing.T) {
	m := newTestManager(t)
	mkfifo(t, filepath.Join(m.runtimeRootDir(), "jobs", "pipe.log"))
	err := runWithTimeout(t, func() error {
		m.readTailRuntime("jobs/pipe.log", 4096)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestArchiveSkipsFIFO(t *testing.T) {
	m := newTestManager(t)
	dir := filepath.Join(m.cfg.SandboxWorkspace, "project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	mkfifo(t, filepath.Join(dir, "pipe"))
	_, archived, err := m.PrepareDownload(context.Background(), "project")
	if err != nil {
		t.Fatalf("prepare download: %v", err)
	}
	if !archived {
		t.Fatal("expected directory archive")
	}
}

func TestSearchTruncatesLongLines(t *testing.T) {
	m := newTestManager(t)
	line := strings.Repeat("a", 4096)
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "long.txt"), []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hits, truncated, err := m.Search(context.Background(), "/", "a", "", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !truncated {
		t.Fatalf("hits=%d truncated=%v", len(hits), truncated)
	}
	if len(hits[0].Text) > maxSearchTextBytes+3 {
		t.Fatalf("text length = %d", len(hits[0].Text))
	}
}

func TestSearchRejectsOversizedPattern(t *testing.T) {
	m := newTestManager(t)
	pattern := strings.Repeat("a", maxSearchPatternBytes+1)
	if _, _, err := m.Search(context.Background(), "/", pattern, "", false, 10); err == nil {
		t.Fatal("expected oversized pattern to be rejected")
	}
	glob := strings.Repeat("a", maxSearchGlobBytes+1)
	if _, _, err := m.Search(context.Background(), "/", "a", glob, false, 10); err == nil {
		t.Fatal("expected oversized glob to be rejected")
	}
}

func TestCleanupOrphanSessionsSkipsProbeErrors(t *testing.T) {
	m := newTestManager(t)
	name := "sessions/probe-error"
	if err := m.writeRuntime(name+"/shell.pid", []byte("999999 generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(m.runtimeRootDir(), filepath.FromSlash(name))
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := m.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := m.CleanupOrphanSessions(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("session was removed after a probe error: %v", err)
	}
}

func TestSessionOwnership(t *testing.T) {
	m := newTestManager(t)
	owner := SessionAccess{UserID: 1}
	other := SessionAccess{UserID: 2}
	if _, err := m.sessionState("shared", owner); err != nil {
		t.Fatal(err)
	}
	if _, err := m.sessionState("shared", other); !errors.Is(err, ErrSessionForbidden) {
		t.Fatalf("err = %v, want ErrSessionForbidden", err)
	}
	if _, err := m.sessionState("shared", owner); err != nil {
		t.Fatalf("owner should reuse session: %v", err)
	}
	if err := m.CloseSession(context.Background(), "shared", other); !errors.Is(err, ErrSessionForbidden) {
		t.Fatalf("close err = %v, want ErrSessionForbidden", err)
	}
}

func TestSessionOwnerSurvivesMissingRuntimeDir(t *testing.T) {
	m := newTestManager(t)
	owner := SessionAccess{UserID: 1}
	if _, err := m.sessionState("kept", owner); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(m.runtimeRootDir(), "sessions", "kept")); err != nil {
		t.Fatal(err)
	}
	if _, err := m.sessionState("kept", SessionAccess{UserID: 2}); !errors.Is(err, ErrSessionForbidden) {
		t.Fatalf("other user err = %v, want ErrSessionForbidden", err)
	}
	// The original owner may recreate the directory after the runtime was
	// cleared by a command or crash.
	if _, err := m.sessionState("kept", owner); err != nil {
		t.Fatalf("owner could not recreate session: %v", err)
	}
}

func TestUnescapeMountPath(t *testing.T) {
	got := unescapeMountPath(`/data/with\040space/and\011tab`)
	if got != "/data/with space/and\ttab" {
		t.Fatalf("unescape = %q", got)
	}
}

func TestSessionOwnerDatabaseOverridesWritableFile(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.sessionState("db-owned", SessionAccess{UserID: 1}); err != nil {
		t.Fatal(err)
	}
	// Simulate a sandbox user replacing the owner file after the session has
	// been established, then a process restart dropping in-memory state.
	if err := m.writeRuntime("sessions/db-owned/owner", []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	m.sessMu.Lock()
	delete(m.sessions, "db-owned")
	m.sessMu.Unlock()
	if _, err := m.sessionState("db-owned", SessionAccess{UserID: 2}); !errors.Is(err, ErrSessionForbidden) {
		t.Fatalf("err = %v, want ErrSessionForbidden", err)
	}
}

func TestResetRuntimeStateFailsRunningJobs(t *testing.T) {
	m := newTestManager(t)
	if err := m.store.CreateJob("run1", DefaultID, "sleep 100", time.Now().Unix(), db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := m.resetRuntimeState(context.Background()); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob("run1")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "failed" || job.ExitCode == nil || *job.ExitCode != -1 {
		t.Fatalf("job = %+v", job)
	}
}

func TestSessionQuotaLeavesNoOrphanDirs(t *testing.T) {
	m := newTestManager(t)
	access := SessionAccess{UserID: 1}
	for i := 0; i < maxSessionsPerUser; i++ {
		if _, err := m.sessionState(fmt.Sprintf("quota-%d", i), access); err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
	}
	for i := 0; i < 8; i++ {
		if _, err := m.sessionState(fmt.Sprintf("rejected-%d", i), access); err == nil {
			t.Fatalf("session %d should have been rejected", i)
		}
	}
	entries, err := os.ReadDir(filepath.Join(m.runtimeRootDir(), "sessions"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != maxSessionsPerUser {
		t.Fatalf("session dirs = %d, want %d", len(entries), maxSessionsPerUser)
	}
}

func TestCleanupOrphanSessions(t *testing.T) {
	m := newTestManager(t)
	name := "sessions/orphan"
	if err := m.writeRuntime(name+"/owner", []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(m.runtimeRootDir(), filepath.FromSlash(name))
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := m.CleanupOrphanSessions(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatalf("orphan dir still exists: %v", err)
	}
}

func TestArchiveLongDirectoryName(t *testing.T) {
	m := newTestManager(t)
	name := strings.Repeat("a", 240)
	dir := filepath.Join(m.cfg.SandboxWorkspace, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, archived, err := m.PrepareDownload(context.Background(), name)
	if err != nil || !archived {
		t.Fatalf("prepare download: archived=%v err=%v", archived, err)
	}
	f, _, err := m.OpenTransfer(strings.TrimPrefix(path, ArchivePrefix))
	if err != nil {
		t.Fatalf("open transfer: %v", err)
	}
	f.Close()
}

func TestArchiveIncludesEmptyDirectory(t *testing.T) {
	m := newTestManager(t)
	if err := os.MkdirAll(filepath.Join(m.cfg.SandboxWorkspace, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	path, archived, err := m.PrepareDownload(context.Background(), "empty")
	if err != nil || !archived {
		t.Fatalf("prepare download: archived=%v err=%v", archived, err)
	}
	f, _, err := m.OpenTransfer(strings.TrimPrefix(path, ArchivePrefix))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatalf("archive has no entries: %v", err)
	}
	if hdr.Name != "empty/" || hdr.Typeflag != tar.TypeDir {
		t.Fatalf("first entry = %q type %d", hdr.Name, hdr.Typeflag)
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Fatalf("unexpected extra archive entry: %v", err)
	}
}

func TestJobsStorageUsageReportsUnattributedFiles(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(m.runtimeRootDir(), "jobs", "aaaa.log")
	if err := os.WriteFile(name, []byte("not-a-db-job"), 0o600); err != nil {
		t.Fatal(err)
	}
	total, unattributed, _, err := m.jobsStorageUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if total < int64(len("not-a-db-job")) || unattributed < int64(len("not-a-db-job")) {
		t.Fatalf("total=%d unattributed=%d", total, unattributed)
	}
}

func TestMoveFileNoReplaceKeepsExistingTarget(t *testing.T) {
	m := newTestManager(t)
	if err := m.WriteFile("a.txt", "a"); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteFile("b.txt", "b"); err != nil {
		t.Fatal(err)
	}
	if err := m.MoveFileNoReplace("a.txt", "b.txt"); err == nil {
		t.Fatal("expected no-replace move to fail")
	}
	if got, err := os.ReadFile(filepath.Join(m.cfg.SandboxWorkspace, "b.txt")); err != nil || string(got) != "b" {
		t.Fatalf("target changed: %q err=%v", got, err)
	}
}

func TestStartBackgroundRejectsLargeCommand(t *testing.T) {
	m := newTestManager(t)
	command := strings.Repeat("x", maxJobCommandBytes+1)
	if _, err := m.StartBackground(context.Background(), command, JobAccess{UserID: 1}); err == nil {
		t.Fatal("expected oversized command to be rejected")
	}
}

func TestSessionRejectsMalformedOwnerFile(t *testing.T) {
	m := newTestManager(t)
	if err := m.writeRuntime("sessions/bad/owner", []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.sessionState("bad", SessionAccess{UserID: 2}); !errors.Is(err, ErrSessionForbidden) {
		t.Fatalf("err = %v, want ErrSessionForbidden", err)
	}
}

func TestWorkspaceQuotaReservationsAreSerialized(t *testing.T) {
	m := newTestManager(t)
	m.cfg.WorkspaceQuota = 100
	const writers = 10
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func(i int) {
			errs <- m.WriteFile(fmt.Sprintf("f-%d.txt", i), strings.Repeat("x", 20))
		}(i)
	}
	success := 0
	for i := 0; i < writers; i++ {
		if err := <-errs; err == nil {
			success++
		}
	}
	if success > 5 {
		t.Fatalf("%d writes succeeded with quota 100 and 20-byte files", success)
	}
	used, err := m.WorkspaceUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if used > 100 {
		t.Fatalf("workspace usage = %d, want <= 100", used)
	}
}

func TestEnsureRuntimeDirsRepairsInvalidSubdirs(t *testing.T) {
	m := newTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	base := m.runtimeRootDir()
	for _, name := range []string{"jobs", "sessions", "transfers", "tmp"} {
		path := filepath.Join(base, name)
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if name == "jobs" {
			if err := os.Symlink(m.cfg.SandboxWorkspace, path); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := m.ensureRuntimeDirs(); err != nil {
			t.Fatalf("repair %s: %v", name, err)
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s was not repaired: info=%v err=%v", name, info, err)
		}
	}
}

func TestCleanupJobDirRemovesInvalidEntries(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(m.runtimeRootDir(), "jobs", "not-a-job")
	if err := os.WriteFile(bad, []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.cleanupJobDir(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Fatalf("invalid job entry was not removed: %v", err)
	}
}

func TestWriteRuntimeRejectsSymlinkedParent(t *testing.T) {
	m := newTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(m.runtimeRootDir(), "sessions", "real")
	if err := os.MkdirAll(real, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(m.runtimeRootDir(), "sessions", "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntime("sessions/link/owner", []byte("1"), 0o600); err == nil {
		t.Fatal("expected symlinked runtime parent to be rejected")
	}
	if _, err := os.Stat(filepath.Join(real, "owner")); !os.IsNotExist(err) {
		t.Fatalf("write followed symlinked parent: %v", err)
	}
}

func TestCleanupJobDirRemovesValidOrphanFiles(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(m.runtimeRootDir(), "jobs", "orphan.log")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.cleanupJobDir(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("valid orphan job file was not removed: %v", err)
	}
}

func TestSessionShellAliveRejectsReusedPID(t *testing.T) {
	m := newLocalTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntime("sessions/reused/shell.pid", []byte(fmt.Sprintf("%d gen", os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	if m.sessionShellAlive(context.Background(), "", "reused", "gen") {
		t.Fatal("reused pid was treated as a live session shell")
	}
}

func TestSessionProcessAliveFallsBackWhenPIDFileMissing(t *testing.T) {
	m := newLocalTestManager(t)
	ctx := context.Background()
	access := SessionAccess{UserID: 1}
	if _, err := m.ExecSession(ctx, "true", "fallback", 5*time.Second, access); err != nil {
		t.Fatalf("start session: %v", err)
	}
	t.Cleanup(func() {
		_ = m.CloseSession(context.Background(), "fallback", SessionAccess{UserID: 1, Admin: true})
	})
	if err := m.removeRuntime("sessions/fallback/shell.pid"); err != nil {
		t.Fatal(err)
	}
	alive, err := m.sessionProcessAlive(ctx, "fallback", "")
	if err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Fatal("live session reported dead when shell.pid was missing")
	}
	if err := m.removeRuntime("sessions/fallback/keep.pid"); err != nil {
		t.Fatal(err)
	}
	alive, err = m.sessionProcessAlive(ctx, "fallback", "")
	if err != nil {
		t.Fatal(err)
	}
	if !alive {
		t.Fatal("live session reported dead when both pid files were missing")
	}
}

func TestUserLifecycleBlocksNewSessionsAndJobs(t *testing.T) {
	m := newLocalTestManager(t)
	release := m.BeginUserLifecycle(9)
	defer release()
	if !m.UserLifecycleBlocked(9) {
		t.Fatal("user lifecycle block was not visible")
	}
	if _, err := m.sessionState("blocked-session", SessionAccess{UserID: 9}); !errors.Is(err, ErrUserLifecycle) {
		t.Fatalf("sessionState err = %v, want ErrUserLifecycle", err)
	}
	if _, err := m.StartBackground(context.Background(), "true", JobAccess{UserID: 9}); !errors.Is(err, ErrUserLifecycle) {
		t.Fatalf("StartBackground err = %v, want ErrUserLifecycle", err)
	}
	release()
	if m.UserLifecycleBlocked(9) {
		t.Fatal("user lifecycle block was not released")
	}
}
