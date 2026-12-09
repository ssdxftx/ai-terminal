package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateHostDirAllowsUserHome(t *testing.T) {
	if err := validateHostDir("workspace", "/home/app/ai-terminal/data"); err != nil {
		t.Fatalf("home path rejected: %v", err)
	}
	if err := validateHostDir("workspace", "/root/ai-terminal/data"); err != nil {
		t.Fatalf("root path rejected: %v", err)
	}
}

func TestValidateHostDirRejectsSymlinkToSensitiveDir(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "data")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	if err := validateHostDir("workspace", link); err == nil {
		t.Fatal("expected symlink target to be rejected")
	}
}

func TestLoadRejectsDatabaseInsideWorkspace(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(dir, "data", "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(dir, "data", "runtime"))
	t.Setenv("AT_DB_PATH", filepath.Join(dir, "data", "workspace", "secret.db"))
	if _, err := Load(); err == nil {
		t.Fatal("expected database inside workspace to be rejected")
	}
}

func TestValidateHostDirRejectsSharedRoots(t *testing.T) {
	for _, root := range []string{"/root", "/home", "/tmp", "/var", "/opt", "/srv"} {
		if err := validateHostDir("workspace", root); err == nil {
			t.Errorf("expected %s to be rejected", root)
		}
	}
}

func TestValidateHostDirRejectsSharedSystemSubdirs(t *testing.T) {
	for _, dir := range []string{"/var/lib", "/var/log", "/var/cache", "/var/spool", "/var/mail", "/var/backups", "/var/lib/docker"} {
		if err := validateHostDir("workspace", dir); err == nil {
			t.Errorf("expected %s to be rejected", dir)
		}
	}
}

func TestValidateHostDirRejectsUserHome(t *testing.T) {
	if err := validateHostDir("workspace", "/home/alice"); err == nil {
		t.Fatal("expected a user home directory to be rejected")
	}
}

func TestValidateHostDirAllowsDedicatedSubdirs(t *testing.T) {
	for _, dir := range []string{"/home/app/ai-terminal/data", "/var/lib/ai-terminal", "/opt/ai-terminal"} {
		if err := validateHostDir("workspace", dir); err != nil {
			t.Errorf("%s rejected: %v", dir, err)
		}
	}
}

func TestLoadRejectsInvalidNetwork(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(dir, "data", "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(dir, "data", "runtime"))
	t.Setenv("AT_SANDBOX_NETWORK", "host")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid network mode to be rejected")
	}
}

func TestLoadRejectsDataDirSharedRoot(t *testing.T) {
	t.Setenv("AT_DATA_DIR", "/tmp")
	if _, err := Load(); err == nil {
		t.Fatal("expected /tmp data dir to be rejected")
	}
}

func setLoadEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(dir, "data", "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(dir, "data", "runtime"))
	t.Setenv("AT_DB_PATH", filepath.Join(dir, "data", "test.db"))
}

func TestLoadRejectsInvalidResourceLimits(t *testing.T) {
	cases := []struct {
		name  string
		key   string
		value string
	}{
		{"nan cpu", "AT_SANDBOX_CPUS", "NaN"},
		{"inf cpu", "AT_SANDBOX_CPUS", "Inf"},
		{"large cpu", "AT_SANDBOX_CPUS", "65"},
		{"large pids", "AT_SANDBOX_PIDS", "70000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setLoadEnv(t)
			t.Setenv(tc.key, tc.value)
			if _, err := Load(); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestLoadClampsWorkspaceQuota(t *testing.T) {
	setLoadEnv(t)
	t.Setenv("AT_WORKSPACE_QUOTA", "1")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WorkspaceQuota != 64<<20 {
		t.Fatalf("quota = %d, want %d", cfg.WorkspaceQuota, int64(64<<20))
	}
}

func TestLoadLocalRuntimeForcesBridge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(dir, "data", "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(dir, "data", "runtime"))
	t.Setenv("AT_SANDBOX_RUNTIME", "local")
	t.Setenv("AT_SANDBOX_NETWORK", "none")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SandboxRuntime != "local" || cfg.SandboxNetwork != "bridge" {
		t.Fatalf("unexpected config: runtime=%q network=%q", cfg.SandboxRuntime, cfg.SandboxNetwork)
	}
}

func TestLoadRejectsInvalidRuntime(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AT_DATA_DIR", filepath.Join(dir, "data"))
	t.Setenv("AT_SANDBOX_WORKSPACE", filepath.Join(dir, "data", "workspace"))
	t.Setenv("AT_RUNTIME_DIR", filepath.Join(dir, "data", "runtime"))
	t.Setenv("AT_SANDBOX_RUNTIME", "podman")
	if _, err := Load(); err == nil {
		t.Fatal("expected invalid runtime mode to be rejected")
	}
}
