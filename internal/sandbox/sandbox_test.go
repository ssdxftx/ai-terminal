package sandbox

import (
	"path/filepath"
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
}

func TestResolveRejectsEscape(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.Resolve("../../etc/passwd"); err == nil {
		t.Fatal("expected escape rejection")
	}
	if _, err := m.Resolve("/workspace/../outside"); err == nil {
		t.Fatal("expected escape rejection for /workspace/..")
	}
	abs, err := m.Resolve("/workspace/sub/file.txt")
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
	entries, err := m.ListDir("dir")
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

	removed, err := m.CleanupJobs(7 * 24 * time.Hour)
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
