package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir, DBPath: filepath.Join(dir, "test.db"), SandboxWorkspace: filepath.Join(dir, "workspace")}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("ensure dirs: %v", err)
	}
	store, err := db.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return &Manager{cfg: cfg, store: store}
}

func TestParseMemory(t *testing.T) {
	cases := map[string]int64{
		"512m": 512 << 20,
		"1g":   1 << 30,
		"256k": 256 << 10,
		"1024": 1024 << 20,
	}
	for in, want := range cases {
		got, err := parseMemory(in)
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if got != want {
			t.Errorf("%q = %d, want %d", in, got, want)
		}
	}
	if _, err := parseMemory("bogus"); err == nil {
		t.Error("expected error for bogus memory")
	}
	if _, err := parseMemory("128g"); err == nil {
		t.Error("expected error for oversized memory")
	}
	if _, err := parseMemory("1e100g"); err == nil {
		t.Error("expected error for overflowing memory")
	}
}

func TestResolveRejectsEscape(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.resolve("../../etc/passwd"); err == nil {
		t.Fatal("expected escape rejection")
	}
	if _, err := m.resolve("/workspace/../outside"); err == nil {
		t.Fatal("expected escape rejection for /workspace/..")
	}
	abs, err := m.resolve("/workspace/sub/file.txt")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := filepath.Join(m.cfg.SandboxWorkspace, "sub", "file.txt")
	if abs != want {
		t.Fatalf("resolve = %q, want %q", abs, want)
	}
}

func TestFileOps(t *testing.T) {
	m := newTestManager(t)
	if err := m.WriteFile("dir/a.txt", "hello"); err != nil {
		t.Fatalf("write: %v", err)
	}
	content, truncated, size, err := m.ReadFile("dir/a.txt", 1024)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if content != "hello" || truncated || size != 5 {
		t.Fatalf("read = %q truncated=%v size=%d", content, truncated, size)
	}
	count, err := m.EditFile("dir/a.txt", "hello", "hi", false)
	if err != nil || count != 1 {
		t.Fatalf("edit = %d, %v", count, err)
	}
	entries, _, err := m.ListDir("dir")
	if err != nil || len(entries) != 1 {
		t.Fatalf("list = %v, %v", entries, err)
	}
	if err := m.MoveFile("dir/a.txt", "b.txt"); err != nil {
		t.Fatalf("move: %v", err)
	}
	if err := m.Delete("b.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, _, _, err := m.ReadFile("b.txt", 10); err == nil {
		t.Fatal("expected not found after delete")
	}
}

func TestLimitedBuffer(t *testing.T) {
	b := &limitedBuffer{max: 4}
	if _, err := b.Write([]byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if b.String() != "abcd" {
		t.Fatalf("buffer = %q", b.String())
	}
	if !b.truncated {
		t.Fatal("expected truncated flag")
	}
}

func TestTransferSignatures(t *testing.T) {
	m := newTestManager(t)
	exp, sig, err := m.SignTransfer("down", "file.txt", time.Minute)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if err := m.VerifyTransfer("down", "file.txt", exp, sig); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := m.VerifyTransfer("up", "file.txt", exp, sig); err == nil {
		t.Fatal("action mismatch should fail")
	}
	if err := m.VerifyTransfer("down", "other.txt", exp, sig); err == nil {
		t.Fatal("path mismatch should fail")
	}
	expired, sig2, _ := m.SignTransfer("down", "file.txt", -time.Minute)
	if err := m.VerifyTransfer("down", "file.txt", expired, sig2); err == nil {
		t.Fatal("expired signature should fail")
	}
}

func TestCleanupJobs(t *testing.T) {
	m := newTestManager(t)
	old := time.Now().Add(-10 * 24 * time.Hour).Unix()
	recent := time.Now().Unix()
	if err := m.store.CreateJob("old", "default", "echo old", old, db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishJob("old", 0, old); err != nil {
		t.Fatal(err)
	}
	if err := m.store.CreateJob("new", "default", "echo new", recent, db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishJob("new", 0, recent); err != nil {
		t.Fatal(err)
	}

	removed, err := m.CleanupJobs(context.Background(), 7*24*time.Hour)
	if err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if _, err := m.store.GetJob("old"); err != db.ErrNotFound {
		t.Fatal("old job should be deleted")
	}
	if _, err := m.store.GetJob("new"); err != nil {
		t.Fatalf("recent job should remain: %v", err)
	}
}

func TestCleanupJobsKeepsRecentlyFinished(t *testing.T) {
	m := newTestManager(t)
	oldCreated := time.Now().Add(-10 * 24 * time.Hour).Unix()
	recentFinish := time.Now().Add(-time.Hour).Unix()
	if err := m.store.CreateJob("late", DefaultID, "echo late", oldCreated, db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := m.store.FinishJob("late", 0, recentFinish); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CleanupJobs(context.Background(), 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.GetJob("late"); err != nil {
		t.Fatalf("recently finished job should remain: %v", err)
	}
}

func TestCleanupJobsKeepsRunning(t *testing.T) {
	m := newTestManager(t)
	oldCreated := time.Now().Add(-10 * 24 * time.Hour).Unix()
	if err := m.store.CreateJob("long", DefaultID, "sleep 100", oldCreated, db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.CleanupJobs(context.Background(), 7*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob("long")
	if err != nil {
		t.Fatalf("running job should remain: %v", err)
	}
	if job.Status != "running" {
		t.Fatalf("status = %q, want running", job.Status)
	}
}

func TestCleanupArchivesIgnoresNonRegular(t *testing.T) {
	m := newTestManager(t)
	root, err := m.openRuntimeRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dir := filepath.Join(m.runtimeRootDir(), "transfers")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 40; i++ {
		name := filepath.Join(dir, fmt.Sprintf("archive-%03d.tar.gz", i))
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-time.Duration(i) * time.Minute)
		if err := os.Chtimes(name, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	fifo := filepath.Join(dir, "pipe.tar.gz")
	mkfifo(t, fifo)
	oldTime := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(fifo, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.cleanupArchives(root, maxArchiveCount); err != nil {
		t.Fatalf("cleanup archives: %v", err)
	}
	if _, err := os.Lstat(fifo); err != nil {
		t.Fatalf("non-regular archive should remain: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	regular := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tar.gz") && e.Type().IsRegular() {
			regular++
		}
	}
	if regular != maxArchiveCount {
		t.Fatalf("regular archives = %d, want %d", regular, maxArchiveCount)
	}
}

func TestWipeWorkspaceKeepsSymlinkTarget(t *testing.T) {
	m := newTestManager(t)
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, "link")); err != nil {
		t.Fatal(err)
	}
	if err := wipeWorkspace(context.Background(), m.cfg.SandboxWorkspace); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("symlink target was modified: %v", err)
	}
}

func TestOpenWorkspaceRejectsSymlinkRoot(t *testing.T) {
	m := newTestManager(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "workspace-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m.cfg.SandboxWorkspace = link
	if err := m.WriteFile("a.txt", "x"); err == nil {
		t.Fatal("expected symlink workspace root to be rejected")
	}
}

func TestWorkspaceQuotaRejectsOversizedWrite(t *testing.T) {
	m := newTestManager(t)
	m.cfg.WorkspaceQuota = 10
	if err := m.WriteFile("a.txt", "12345678"); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	if _, err := m.WriteFileFrom("b.txt", strings.NewReader("12345"), 5); err == nil {
		t.Fatal("expected workspace quota error")
	}
	if _, err := m.EditFile("a.txt", "1", "1234", true); err == nil {
		t.Fatal("expected workspace quota error from edit")
	}
	if got, _, _, err := m.ReadFile("a.txt", 100); err != nil || got != "12345678" {
		t.Fatalf("file changed after rejected edit: %q, %v", got, err)
	}
}

func TestWorkspaceQuotaCountsUserAtWriteFiles(t *testing.T) {
	m := newTestManager(t)
	m.cfg.WorkspaceQuota = 100
	first := strings.Repeat("x", 100)
	if err := m.WriteFile(".at-write-user", first); err != nil {
		t.Fatalf("first write: %v", err)
	}
	used, err := m.WorkspaceUsage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if used != int64(len(first)) {
		t.Fatalf("usage = %d, want %d", used, len(first))
	}
	if err := m.WriteFile(".at-write-second", "x"); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("second write err = %v, want ErrQuotaExceeded", err)
	}
	if got, _, _, err := m.ReadFile(".at-write-user", 200); err != nil || got != first {
		t.Fatalf("user file was removed or changed: %q, %v", got, err)
	}
}

func TestWorkspaceQuotaCacheInvalidatedByDelete(t *testing.T) {
	m := newTestManager(t)
	m.cfg.WorkspaceQuota = 10
	if err := m.WriteFile("a.txt", "12345678"); err != nil {
		t.Fatalf("initial write: %v", err)
	}
	if err := m.Delete("a.txt"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := m.WriteFile("b.txt", "12345678"); err != nil {
		t.Fatalf("write after delete should see freed quota: %v", err)
	}
}

func TestKillJobWithoutPIDKeepsRunning(t *testing.T) {
	m := newTestManager(t)
	id := "job1"
	if err := m.store.CreateJob(id, DefaultID, "sleep 60", time.Now().Unix(), db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.killJob(context.Background(), id, job); err == nil {
		t.Fatal("expected error when pid is unavailable")
	}
	got, err := m.store.GetJob(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "running" {
		t.Fatalf("status = %q, want running", got.Status)
	}
}

func TestParsePIDGeneration(t *testing.T) {
	pid, gen, err := parsePIDGeneration("123 abc")
	if err != nil || pid != 123 || gen != "abc" {
		t.Fatalf("parse = %d %q %v", pid, gen, err)
	}
	pid, gen, err = parsePIDGeneration("456")
	if err != nil || pid != 456 || gen != "" {
		t.Fatalf("legacy parse = %d %q %v", pid, gen, err)
	}
	for _, raw := range []string{"", "0", "-1", "abc", "1 2 3"} {
		if _, _, err := parsePIDGeneration(raw); err == nil {
			t.Fatalf("parsePIDGeneration(%q) succeeded", raw)
		}
	}
}

func TestDeleteContextHonorsCancellation(t *testing.T) {
	m := newTestManager(t)
	if err := m.WriteFile("dir/a.txt", "x"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := m.DeleteContext(ctx, "dir"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if _, _, _, err := m.ReadFile("dir/a.txt", 10); err != nil {
		t.Fatalf("file should remain: %v", err)
	}
}

func TestExecEnvironmentUsesWritableHome(t *testing.T) {
	env := execEnvironment()
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "HOME=/tmp") || !strings.Contains(joined, "TMPDIR=/tmp") {
		t.Fatalf("exec environment = %v", env)
	}
}

func TestKillUserJobsFailureKeepsRunningStatus(t *testing.T) {
	m := newTestManager(t)
	uid := int64(7)
	owner := db.JobOwner{UserID: &uid}
	if err := m.store.CreateJob("retry-job", DefaultID, "sleep 60", time.Now().Unix(), owner); err != nil {
		t.Fatal(err)
	}
	if err := m.KillUserJobs(context.Background(), uid); err == nil {
		t.Fatal("expected kill failure without a sandbox")
	}
	job, err := m.store.GetJob("retry-job")
	if err != nil {
		t.Fatal(err)
	}
	if job.Status != "running" {
		t.Fatalf("status = %q, want running for retry", job.Status)
	}
}

func TestKillJobTerminalStillProbesProcesses(t *testing.T) {
	m := newTestManager(t)
	if err := m.store.CreateJob("done-job", DefaultID, "true", time.Now().Unix(), db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.store.SetJobFinished("done-job", "finished", 0, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	job, err := m.store.GetJob("done-job")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.killJob(context.Background(), "done-job", job); err == nil {
		t.Fatal("terminal job kill skipped process verification")
	}
}

func TestSearchSingleFileAppliesGlob(t *testing.T) {
	m := newTestManager(t)
	if err := os.WriteFile(filepath.Join(m.cfg.SandboxWorkspace, "note.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hits, _, err := m.Search(context.Background(), "note.txt", "needle", "*.go", false, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("single file ignored glob: %+v", hits)
	}
	hits, _, err = m.Search(context.Background(), "note.txt", "needle", "*.txt", false, 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("matching glob hits=%+v err=%v", hits, err)
	}
}

func TestCleanupArchivesReturnsScanError(t *testing.T) {
	m := newTestManager(t)
	if err := m.ensureRuntimeDirs(); err != nil {
		t.Fatal(err)
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.RemoveAll("transfers"); err != nil {
		t.Fatal(err)
	}
	f, err := root.OpenFile("transfers", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, _, err := m.cleanupArchives(root, maxArchiveCount); err == nil {
		t.Fatal("expected archive scan error for a non-directory transfers entry")
	}
}
