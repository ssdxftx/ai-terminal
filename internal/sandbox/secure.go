package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	// maxReadBytes caps a single fs_read response to avoid unbounded allocations.
	maxReadBytes = 8 << 20
	// maxEditBytes caps files loaded for in-place editing.
	maxEditBytes = 8 << 20
	// maxWriteBytes caps direct fs_write content.
	maxWriteBytes = 8 << 20
	// maxDirEntries caps one directory listing.
	maxDirEntries = 2048
)

// runtimeRoot returns the host directory holding control-process state. It is
// bind mounted into the sandbox at runtimeContainerDir, never below the shared
// workspace, so workspace symlinks cannot redirect host-side runtime writes.
func (m *Manager) runtimeRootDir() string {
	if strings.TrimSpace(m.cfg.RuntimeDir) != "" {
		return m.cfg.RuntimeDir
	}
	return filepath.Join(m.cfg.DataDir, "runtime")
}

func (m *Manager) jobsDir() string {
	return filepath.Join(m.runtimeRootDir(), "jobs")
}

func (m *Manager) ensureRuntimeDirs() error {
	base := m.runtimeRootDir()
	if err := os.MkdirAll(base, 0o750); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if info, err := os.Lstat(base); err != nil {
		return fmt.Errorf("stat runtime dir: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("runtime dir must not be a symbolic link")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("open runtime dir: %w", err)
	}
	defer root.Close()
	for _, name := range []string{"jobs", "sessions", "transfers", "tmp"} {
		if err := root.MkdirAll(name, 0o777); err != nil {
			return fmt.Errorf("create runtime subdir %s: %w", name, err)
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("stat runtime subdir %s: %w", name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("runtime subdir %s must not be a symbolic link", name)
		}
	}
	return nil
}

func (m *Manager) openRuntimeRoot() (*os.Root, error) {
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	return os.OpenRoot(m.runtimeRootDir())
}

func (m *Manager) openWorkspaceRoot() (*os.Root, error) {
	return os.OpenRoot(m.workspacePath())
}

func (m *Manager) workspacePath() string {
	root, err := filepath.Abs(m.cfg.SandboxWorkspace)
	if err != nil {
		return m.cfg.SandboxWorkspace
	}
	return root
}

// normalizeRel maps a user path to a clean slash-free relative path rooted at
// the workspace. "/workspace" is only stripped as a complete path prefix.
func normalizeRel(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	switch {
	case rel == "/workspace":
		rel = ""
	case strings.HasPrefix(rel, "/workspace/"):
		rel = strings.TrimPrefix(rel, "/workspace/")
	}
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" || rel == "." {
		return ".", nil
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) || filepath.IsAbs(clean) {
		return "", ErrPathEscape
	}
	return clean, nil
}

func joinRel(base, child string) string {
	if base == "" || base == "." {
		return child
	}
	return filepath.Join(base, child)
}

// Open returns a workspace file and its metadata without allowing symlinks to
// escape the workspace.
func (m *Manager) Open(rel string) (*os.File, os.FileInfo, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, nil, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	info, err := root.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, ErrIsDir
	}
	f, err := root.Open(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if fi.IsDir() {
		f.Close()
		return nil, nil, ErrIsDir
	}
	return f, fi, nil
}

// OpenDirRoot returns a nested root anchored at a workspace directory. Paths
// resolved through it cannot leave that directory.
func (m *Manager) OpenDirRoot(rel string) (*os.Root, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	info, err := root.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotExist
		}
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrIsDir
	}
	return root.OpenRoot(name)
}

func (m *Manager) writeFileAtomic(rel string, src io.Reader, maxSize int64) (int64, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return 0, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	parent := filepath.Dir(name)
	if parent != "." {
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return 0, err
		}
	}
	suffix, err := randomToken(8)
	if err != nil {
		return 0, err
	}
	tmpName := filepath.Join(parent, ".at-write-"+suffix)
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	limited := io.LimitReader(src, maxSize+1)
	n, copyErr := io.Copy(f, limited)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = root.Remove(tmpName)
		if copyErr != nil {
			return n, copyErr
		}
		return n, closeErr
	}
	if n > maxSize {
		_ = root.Remove(tmpName)
		return n, fmt.Errorf("content exceeds %d bytes", maxSize)
	}
	if err := root.Rename(tmpName, name); err != nil {
		_ = root.Remove(tmpName)
		return n, err
	}
	return n, nil
}

func (m *Manager) readRuntime(name string) ([]byte, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}

func (m *Manager) writeRuntime(name string, data []byte, perm os.FileMode) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if parent := filepath.Dir(name); parent != "." {
		if err := root.MkdirAll(parent, 0o777); err != nil {
			return err
		}
	}
	return root.WriteFile(name, data, perm)
}

func (m *Manager) removeRuntime(name string) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return root.Remove(name)
}

func (m *Manager) removeRuntimeAll(name string) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(name)
}
