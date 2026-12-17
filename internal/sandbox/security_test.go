package sandbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func TestRuntimeDirIgnoresWorkspaceSymlink(t *testing.T) {
	m := newTestManager(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, ".jobs")); err != nil {
		t.Fatal(err)
	}
	if err := m.writeRuntime("jobs/escape.sh", []byte("touch /tmp/pwned"), 0o755); err != nil {
		t.Fatalf("write runtime: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escape.sh")); err == nil {
		t.Fatal("runtime write followed a workspace symlink")
	}
	if _, err := os.Stat(filepath.Join(m.jobsDir(), "escape.sh")); err != nil {
		t.Fatalf("expected runtime file: %v", err)
	}
}

func TestWriteFileDoesNotFollowDanglingSymlink(t *testing.T) {
	m := newTestManager(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, "evil.txt")); err != nil {
		t.Fatal(err)
	}
	if err := m.WriteFile("evil.txt", "owned"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := os.Stat(outside); err == nil {
		t.Fatal("write escaped through a symlink")
	}
	content, _, _, err := m.ReadFile("evil.txt", 64)
	if err != nil || content != "owned" {
		t.Fatalf("workspace file = %q, %v", content, err)
	}
}

func TestOpenRejectsAbsoluteSymlinkEscape(t *testing.T) {
	m := newTestManager(t)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(m.cfg.SandboxWorkspace, "leak.txt")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Open("leak.txt"); err == nil {
		t.Fatal("expected symlink escape to be rejected")
	}
}

func TestCloseSessionKeepsOutsideFiles(t *testing.T) {
	m := newTestManager(t)
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, ".sessions")); err != nil {
		t.Fatal(err)
	}
	if err := m.CloseSession(context.Background(), "passwd", SessionAccess{Admin: true}); err != nil {
		t.Fatalf("close session: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("outside file was removed: %v", err)
	}
}

func TestJobStatusIgnoresSymlinkedLog(t *testing.T) {
	m := newTestManager(t)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.jobsDir(), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(m.jobsDir(), "abc.log")); err != nil {
		t.Fatal(err)
	}
	if err := m.store.CreateJob("abc", "default", "echo hi", 100, db.JobOwner{}); err != nil {
		t.Fatal(err)
	}
	view, err := m.jobStatus(context.Background(), "abc")
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if strings.Contains(view.Output, "top-secret") {
		t.Fatal("job output leaked through a symlink")
	}
}

func TestReadFileHardLimit(t *testing.T) {
	m := newTestManager(t)
	big := strings.Repeat("a", maxReadBytes+1024)
	if _, err := m.WriteFileFrom("big.txt", strings.NewReader(big), int64(len(big))); err != nil {
		t.Fatal(err)
	}
	content, truncated, size, err := m.ReadFile("big.txt", 1<<40)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(content) != maxReadBytes || !truncated || size != int64(len(big)) {
		t.Fatalf("len=%d truncated=%v size=%d", len(content), truncated, size)
	}
}

func TestWriteFileFromExclusiveRefusesExisting(t *testing.T) {
	m := newTestManager(t)
	if err := m.WriteFile("keep.txt", "old"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.WriteFileFromExclusive("keep.txt", strings.NewReader("new"), 16); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists, got %v", err)
	}
	content, _, _, err := m.ReadFile("keep.txt", 16)
	if err != nil || content != "old" {
		t.Fatalf("existing file was modified: %q %v", content, err)
	}
}

func TestWriteFileFromRejectsOversize(t *testing.T) {
	m := newTestManager(t)
	_, err := m.WriteFileFrom("limited.txt", strings.NewReader("0123456789"), 5)
	if err == nil {
		t.Fatal("expected oversize error")
	}
	if _, _, _, err := m.ReadFile("limited.txt", 64); err == nil {
		t.Fatal("oversize upload left a target file")
	}
}

func TestEditFileRejectsAmplificationBeforeAllocation(t *testing.T) {
	m := newTestManager(t)
	if err := m.WriteFile("big.txt", strings.Repeat(" ", maxEditBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := m.EditFile("big.txt", " ", "  ", true); err == nil {
		t.Fatal("expected edit amplification to be rejected")
	}
	content, _, _, err := m.ReadFile("big.txt", 16)
	if err != nil {
		t.Fatal(err)
	}
	if content != "                " {
		t.Fatalf("file changed after rejected edit: %q", content)
	}
}

func TestDeleteDoesNotFollowSymlink(t *testing.T) {
	m := newTestManager(t)
	outside := t.TempDir()
	sentinel := filepath.Join(outside, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(m.cfg.SandboxWorkspace, "link")); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete("link"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("outside file was removed: %v", err)
	}
}
