package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadCanonicalizesSymlinkedDBPath(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	if err := os.MkdirAll(realDir, 0o750); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	t.Setenv("AT_ALLOW_TMP_DATA", "1")
	t.Setenv("AT_DATA_DIR", filepath.Join(realDir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(realDir, "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(realDir, "runtime"))
	t.Setenv("AT_DB_PATH", filepath.Join(link, "db", "test.db"))
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := filepath.Join(realDir, "db", "test.db")
	if cfg.DBPath != want {
		t.Fatalf("DBPath = %q, want canonical %q", cfg.DBPath, want)
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("EnsureDirs: %v", err)
	}
}
