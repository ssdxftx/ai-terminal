package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
	// maxRuntimeReadBytes caps control files such as .exit, .pid and session metadata.
	maxRuntimeReadBytes = 1 << 20
	// runtimeDirPerm keeps runtime state private while still allowing the
	// container's root user to access the bind mount.
	runtimeDirPerm = 0o750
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

// runtimeDirPerm allows local commands to use their own job/session files
// while keeping the control process and the sandbox in a shared group.
func (m *Manager) runtimeDirPerm() os.FileMode {
	if m.isLocal() {
		return 0o770 | os.ModeSetgid
	}
	return runtimeDirPerm
}

// workspaceDirPerm gives local commands write access to server-created files
// through a shared setgid group.
func (m *Manager) workspaceDirPerm() os.FileMode {
	if m.isLocal() {
		return 0o770 | os.ModeSetgid
	}
	return 0o755
}

func (m *Manager) workspaceFilePerm() os.FileMode {
	if m.isLocal() {
		return 0o660
	}
	return 0o644
}

func (m *Manager) jobsDir() string {
	return filepath.Join(m.runtimeRootDir(), "jobs")
}

func (m *Manager) ensureRuntimeDirs() error {
	base := m.runtimeRootDir()
	if m.runtimeReady.Load() {
		ok := false
		if info, err := os.Lstat(base); err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0 {
			ok = true
			for _, name := range []string{"jobs", "sessions", "transfers", "tmp"} {
				sub, err := os.Lstat(filepath.Join(base, name))
				if err != nil || !sub.IsDir() || sub.Mode()&os.ModeSymlink != 0 {
					ok = false
					break
				}
			}
		}
		if ok {
			return nil
		}
		m.runtimeReady.Store(false)
	}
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
		if err := root.MkdirAll(name, m.runtimeDirPerm().Perm()); err != nil {
			return fmt.Errorf("create runtime subdir %s: %w", name, err)
		}
		info, err := root.Lstat(name)
		if err != nil {
			return fmt.Errorf("stat runtime subdir %s: %w", name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("runtime subdir %s must not be a symbolic link", name)
		}
		if dir, err := openDirFile(root, name); err == nil {
			_ = dir.Chmod(m.runtimeDirPerm())
			_ = dir.Close()
		}
	}
	m.runtimeReady.Store(true)
	return nil
}

func (m *Manager) openRuntimeRoot() (*os.Root, error) {
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	return os.OpenRoot(m.runtimeRootDir())
}

func (m *Manager) openWorkspaceRoot() (*os.Root, error) {
	path := m.workspacePath()
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("workspace must not be a symbolic link")
	}
	if !info.IsDir() {
		return nil, errors.New("workspace is not a directory")
	}
	return os.OpenRoot(path)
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

// openRegularFile opens an existing path only when it is a regular file. The
// non-blocking flag prevents FIFOs from hanging the control process, and
// O_NOFOLLOW rejects symlinks even when they point inside the same root.
func openRegularFile(root *os.Root, name string, flag int) (*os.File, os.FileInfo, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, ErrIsDir
	}
	if !info.Mode().IsRegular() {
		return nil, nil, ErrNotRegular
	}
	f, err := root.OpenFile(name, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, ErrNotRegular
	}
	return f, fi, nil
}

// OpenRegularFile opens a regular file through an existing root and rejects
// symlinks or special files. It is used by callers that already hold a root.
func OpenRegularFile(root *os.Root, name string) (*os.File, os.FileInfo, error) {
	return openRegularFile(root, name, os.O_RDONLY)
}

func openDirFile(root *os.Root, name string) (*os.File, error) {
	// os.Root follows symlinks only within the root, so a directory symlink
	// that stays inside the workspace is safe to open.
	info, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrIsDir
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !fi.IsDir() {
		f.Close()
		return nil, ErrIsDir
	}
	return f, nil
}

// Open returns a workspace file and its metadata without allowing symlinks to
// escape the workspace or special files to block the caller.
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
	f, fi, err := openRegularFile(root, name, os.O_RDONLY)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, err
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
	// Every write path, including in-place edits, must honor the workspace
	// quota. UploadAllowance already accounts for the existing file size.
	if m.cfg.WorkspaceQuota > 0 {
		allowance, err := m.UploadAllowance(context.Background(), rel)
		if err != nil {
			return 0, err
		}
		if allowance <= 0 {
			return 0, errors.New("workspace quota exceeded")
		}
		if maxSize > allowance {
			maxSize = allowance
		}
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	oldSize := int64(0)
	if m.cfg.WorkspaceQuota > 0 {
		if st, statErr := root.Lstat(name); statErr == nil && st.Mode().IsRegular() {
			oldSize = st.Size()
		}
	}
	parent := filepath.Dir(name)
	if parent != "." {
		if err := root.MkdirAll(parent, m.workspaceDirPerm().Perm()); err != nil {
			return 0, err
		}
	}
	suffix, err := randomToken(8)
	if err != nil {
		return 0, err
	}
	tmpName := filepath.Join(parent, ".at-write-"+suffix)
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, m.workspaceFilePerm())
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
	if m.cfg.WorkspaceQuota > 0 {
		m.adjustWorkspaceUsage(n - oldSize)
	}
	return n, nil
}

func mkdirAllSafe(root *os.Root, dir string, perm os.FileMode) error {
	if dir == "" || dir == "." {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(filepath.Clean(dir), string(os.PathSeparator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := root.Lstat(cur)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return ErrNotRegular
			}
			if !info.IsDir() {
				return ErrIsDir
			}
			continue
		}
		if !os.IsNotExist(err) {
			return err
		}
		if err := root.Mkdir(cur, perm.Perm()); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) readRuntime(name string) ([]byte, error) {
	return m.readRuntimeLimit(name, maxRuntimeReadBytes)
}

func (m *Manager) readRuntimeLimit(name string, limit int64) ([]byte, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, _, err := openRegularFile(root, name, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrFileTooBig
	}
	return data, nil
}

// writeRuntime writes control files through an atomic temporary file. This
// replaces pre-existing FIFOs instead of blocking on them.
func (m *Manager) writeRuntime(name string, data []byte, perm os.FileMode) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	parent := filepath.Dir(name)
	if err := mkdirAllSafe(root, parent, m.runtimeDirPerm()); err != nil {
		return err
	}
	suffix, err := randomToken(8)
	if err != nil {
		return err
	}
	tmpName := filepath.Join(parent, ".at-runtime-"+suffix)
	f, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = root.Remove(tmpName)
		if writeErr != nil {
			return writeErr
		}
		return closeErr
	}
	if err := root.Rename(tmpName, name); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	return nil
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
