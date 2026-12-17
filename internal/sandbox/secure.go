package sandbox

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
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

// runtimeBasePerm keeps the runtime root itself read-only for the sandbox
// group. Commands may write jobs/sessions, but cannot rename or replace the
// private transfers/tmp children.
func (m *Manager) runtimeBasePerm() os.FileMode {
	return 0o750
}

func (m *Manager) runtimeSubdirPerm(name string) os.FileMode {
	switch name {
	case "transfers":
		return 0o700
	case "tmp":
		return 0o750
	default:
		return m.runtimeDirPerm()
	}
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
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	base := m.runtimeRootDir()
	subdirs := []struct {
		name string
		perm os.FileMode
	}{
		{"jobs", m.runtimeSubdirPerm("jobs")},
		{"sessions", m.runtimeSubdirPerm("sessions")},
		// Archives and internal temporaries are control-process state. The
		// sandbox never needs to write them, so keep them private even in
		// local mode; Docker only mounts jobs and sessions into the sandbox.
		{"transfers", m.runtimeSubdirPerm("transfers")},
		{"tmp", m.runtimeSubdirPerm("tmp")},
	}
	if m.runtimeReady.Load() && !m.runtimeBaseNeedsRepair(base) {
		root, err := os.OpenRoot(base)
		if err == nil {
			ok := true
			for _, item := range subdirs {
				if !m.runtimeSubdirHealthy(root, item.name, item.perm) {
					ok = false
					break
				}
			}
			root.Close()
			if ok {
				return nil
			}
		}
		m.runtimeReady.Store(false)
	}
	if info, err := os.Lstat(base); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		if err := os.RemoveAll(base); err != nil {
			return fmt.Errorf("remove invalid runtime dir: %w", err)
		}
	}
	if err := os.MkdirAll(base, m.runtimeBasePerm().Perm()); err != nil {
		return fmt.Errorf("create runtime dir: %w", err)
	}
	if info, err := os.Lstat(base); err != nil {
		return fmt.Errorf("stat runtime dir: %w", err)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return errors.New("runtime dir must not be a symbolic link")
	}
	if err := m.prepareRuntimeBase(base); err != nil {
		return fmt.Errorf("prepare runtime dir: %w", err)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("open runtime dir: %w", err)
	}
	defer root.Close()
	for _, item := range subdirs {
		info, statErr := root.Lstat(item.name)
		if statErr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
			if err := root.RemoveAll(item.name); err != nil {
				return fmt.Errorf("remove invalid runtime subdir %s: %w", item.name, err)
			}
		}
		if err := root.MkdirAll(item.name, item.perm.Perm()); err != nil {
			return fmt.Errorf("create runtime subdir %s: %w", item.name, err)
		}
		info, err := root.Lstat(item.name)
		if err != nil {
			return fmt.Errorf("stat runtime subdir %s: %w", item.name, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("runtime subdir %s must be a directory", item.name)
		}
		if err := m.prepareRuntimeSubdir(root, item.name, item.perm); err != nil {
			return fmt.Errorf("prepare runtime subdir %s: %w", item.name, err)
		}
	}
	m.runtimeReady.Store(true)
	return nil
}

func (m *Manager) runtimeSubdirHealthy(root *os.Root, name string, perm os.FileMode) bool {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	if info.Mode().Perm() != perm.Perm() || info.Mode()&os.ModeSetgid != perm&os.ModeSetgid {
		return false
	}
	if !m.isLocal() || os.Geteuid() != 0 {
		return true
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	switch name {
	case "jobs", "sessions":
		return int(st.Uid) == 0 && (m.localGID <= 0 || int(st.Gid) == m.localGID)
	default:
		return int(st.Uid) == 0 && int(st.Gid) == 0
	}
}

func (m *Manager) runtimeBaseNeedsRepair(base string) bool {
	info, err := os.Lstat(base)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return true
	}
	want := m.runtimeBasePerm()
	if info.Mode().Perm() != want.Perm() || info.Mode()&os.ModeSetgid != want&os.ModeSetgid {
		return true
	}
	if m.isLocal() && os.Geteuid() == 0 {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != 0 || (m.localGID > 0 && int(st.Gid) != m.localGID) {
			return true
		}
	}
	return false
}

func (m *Manager) prepareRuntimeBase(base string) error {
	info, err := os.Lstat(base)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("runtime dir must be a directory")
	}
	if m.isLocal() && os.Geteuid() == 0 {
		if m.localGID > 0 {
			if err := os.Chown(base, 0, m.localGID); err != nil {
				return err
			}
		}
	}
	return os.Chmod(base, m.runtimeBasePerm())
}

// prepareRuntimeSubdir restores the ownership and setgid bits that local
// commands need. The runtime root may have been created by the entrypoint,
// recreated by a reset, or modified outside this process, so relying only on
// parent-directory setgid inheritance would silently break jobs and sessions.
func (m *Manager) prepareRuntimeSubdir(root *os.Root, name string, perm os.FileMode) error {
	f, err := openDirFile(root, name)
	if err != nil {
		return err
	}
	defer f.Close()
	if m.isLocal() && os.Geteuid() == 0 {
		switch name {
		case "jobs", "sessions":
			if m.localGID > 0 {
				if err := f.Chown(0, m.localGID); err != nil {
					return err
				}
			}
			perm = 0o770 | os.ModeSetgid
		case "transfers", "tmp":
			// These directories are control-process private. Keep the owner
			// root even if a previous reset inherited the sandbox group.
			if err := f.Chown(0, 0); err != nil {
				return err
			}
			if name == "transfers" {
				perm = 0o700
			} else {
				perm = 0o750
			}
		}
	}
	return f.Chmod(perm)
}

func (m *Manager) openRuntimeRoot() (*os.Root, error) {
	if err := m.ensureRuntimeDirs(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(m.runtimeRootDir())
	if err == nil {
		return root, nil
	}
	// The directory may have been removed outside the control process while
	// the health cache was still fresh. Repair once before failing.
	m.runtimeReady.Store(false)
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
// NormalizePath exposes the same workspace-relative validation used by file
// operations so transfer URLs sign the effective path.
func NormalizePath(rel string) (string, error) {
	return normalizeRel(rel)
}

func normalizeRel(rel string) (string, error) {
	rel = strings.TrimSpace(rel)
	if len(rel) > 4096 {
		return "", ErrPathTooLong
	}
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

func procFDRoot(root *os.Root) bool {
	return root != nil && strings.HasPrefix(root.Name(), "/proc/self/fd/")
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
	var f *os.File
	if procFDRoot(root) {
		f, err = root.OpenFile(name, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	} else {
		f, err = openBeneath(root.Name(), name, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	}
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

// previewFullPath resolves a path beneath a signed site directory without
// leaving that directory.
func previewFullPath(siteRel, cleanRel string) (string, error) {
	siteName, err := normalizeRel(siteRel)
	if err != nil {
		return "", err
	}
	child, err := normalizeRel(cleanRel)
	if err != nil {
		return "", err
	}
	if child == "." {
		return siteName, nil
	}
	if siteName == "." {
		return child, nil
	}
	full := filepath.Join(siteName, child)
	if !within(siteName, full) {
		return "", ErrPathEscape
	}
	return full, nil
}

// PreviewDirExists reports whether a site-relative path is a directory without
// following symlinks at any component.
func (m *Manager) PreviewDirExists(siteRel, cleanRel string) bool {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	full, err := previewFullPath(siteRel, cleanRel)
	if err != nil {
		return false
	}
	f, err := openBeneathNoSymlinks(m.workspacePath(), filepath.ToSlash(full),
		os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	fi, err := f.Stat()
	return err == nil && fi.IsDir()
}

// OpenPreviewFile opens a regular file inside a signed site directory while
// rejecting symlinks in every path component, so a site cannot link to files
// outside the directory covered by its preview token.
func (m *Manager) OpenPreviewFile(siteRel, cleanRel string) (*os.File, os.FileInfo, error) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	return m.openPreviewLocked(siteRel, cleanRel)
}

// OpenPreviewPath opens a preview path in one anchored lookup. It reports
// whether the path is a directory so callers can redirect or try index.html
// without a separate existence probe.
func (m *Manager) OpenPreviewPath(siteRel, cleanRel string) (*os.File, os.FileInfo, bool, error) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	f, fi, err := m.openPreviewLocked(siteRel, cleanRel)
	if errors.Is(err, ErrIsDir) {
		return nil, fi, true, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	return f, fi, false, nil
}

func (m *Manager) openPreviewLocked(siteRel, cleanRel string) (*os.File, os.FileInfo, error) {
	full, err := previewFullPath(siteRel, cleanRel)
	if err != nil {
		return nil, nil, err
	}
	f, err := openBeneathNoSymlinks(m.workspacePath(), filepath.ToSlash(full),
		os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ELOOP) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, mapBeneathError(err)
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if fi.IsDir() {
		f.Close()
		return nil, fi, ErrIsDir
	}
	if !fi.Mode().IsRegular() {
		f.Close()
		return nil, nil, ErrNotRegular
	}
	return f, fi, nil
}

// cleanupWorkspaceWriteTempManifests removes atomic-write temporary files
// recorded by previous processes. Only paths explicitly recorded in the
// private runtime directory are touched, so user files that happen to use the
// same prefix remain intact.
func (m *Manager) cleanupWorkspaceWriteTempManifests(ctx context.Context) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		return
	}
	defer root.Close()
	dir, err := root.Open("tmp")
	if err != nil {
		return
	}
	names, _ := dir.ReadDir(maxRuntimeScanEntries + 1)
	dir.Close()
	if len(names) > maxRuntimeScanEntries {
		names = names[:maxRuntimeScanEntries]
	}
	wsRoot, err := m.openWorkspaceRoot()
	if err != nil {
		return
	}
	defer wsRoot.Close()
	for _, entry := range names {
		if err := ctx.Err(); err != nil {
			return
		}
		name := entry.Name()
		if !strings.HasPrefix(name, ".at-write-manifest-") || entry.IsDir() {
			continue
		}
		f, _, err := openRegularFileNoSymlinks(root, "tmp/"+name, os.O_RDONLY)
		if err != nil {
			continue
		}
		data, readErr := io.ReadAll(io.LimitReader(f, 4097))
		f.Close()
		if readErr != nil || len(data) == 0 || len(data) > 4096 {
			_ = root.Remove("tmp/" + name)
			continue
		}
		rel, err := normalizeRel(string(data))
		if err == nil && rel != "." && strings.HasPrefix(filepath.Base(rel), ".at-write-") {
			_ = wsRoot.Remove(rel)
		}
		_ = root.Remove("tmp/" + name)
	}
}

// openRegularFileNoSymlinks is used for runtime control files, where a
// sandbox-writable intermediate directory must not redirect reads or writes
// through a symlink.
func openRegularFileNoSymlinks(root *os.Root, name string, flag int) (*os.File, os.FileInfo, error) {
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
	var f *os.File
	if procFDRoot(root) {
		f, err = root.OpenFile(name, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	} else {
		f, err = openBeneathNoSymlinks(root.Name(), name, flag|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	}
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

func openDirFile(root *os.Root, name string) (*os.File, error) {
	// openat2 rejects root escapes and nested mounts. Symlinked directories
	// that stay inside the root are allowed, matching ListDir's display logic.
	var f *os.File
	var err error
	if procFDRoot(root) {
		f, err = root.OpenFile(name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	} else {
		f, err = openBeneath(root.Name(), name, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK, 0)
	}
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
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	return m.openWorkspaceFile(rel)
}

func (m *Manager) openWorkspaceFile(rel string) (*os.File, os.FileInfo, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, nil, err
	}
	if err := m.ensureMountBoundary(name); err != nil {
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
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, err
	}
	if err := m.ensureResolvedMountBoundary(name); err != nil {
		return nil, err
	}
	mounts, err := mountPointsChecked()
	if err != nil {
		return nil, fmt.Errorf("read mount table: %w", err)
	}
	canonicalRoot := canonicalMountPath(m.workspacePath())
	target := canonicalMountPath(filepath.Join(m.workspacePath(), filepath.FromSlash(name)))
	strictNestedMount := false
	prefix := target
	if target != "/" {
		prefix += "/"
	}
	for mount := range mounts {
		if mount == canonicalRoot {
			continue
		}
		if strings.HasPrefix(mount, prefix) {
			strictNestedMount = true
			break
		}
	}
	if mountWithinCanonical(mounts, canonicalRoot, target) || strictNestedMount {
		return nil, ErrCrossDevice
	}
	f, err := openBeneathNoSymlinks(m.workspacePath(), filepath.ToSlash(name),
		os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotExist
		}
		return nil, mapBeneathError(err)
	}
	defer f.Close()
	return os.OpenRoot(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
}

type atomicFileMeta struct {
	mode     os.FileMode
	uid, gid int
	hasOwner bool
}

func (m *Manager) writeFileAtomic(ctx context.Context, rel string, src io.Reader, maxSize int64, exclusive bool) (int64, error) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	opCtx, cancel := m.operationContext(ctx)
	defer cancel()
	return m.writeFileAtomicMeta(opCtx, rel, src, maxSize, exclusive, nil)
}

func (m *Manager) workspacePathLockIndex(name string) uint32 {
	canonical := canonicalMountPath(filepath.Join(m.workspacePath(), filepath.FromSlash(name)))
	pathHash := fnv.New32a()
	_, _ = pathHash.Write([]byte(canonical))
	return pathHash.Sum32() % uint32(len(m.writePathLocks))
}

func (m *Manager) workspacePathLockIndices(names ...string) []uint32 {
	indices := make([]uint32, 0, len(names))
	seen := make(map[uint32]struct{}, len(names))
	for _, name := range names {
		idx := m.workspacePathLockIndex(name)
		if _, ok := seen[idx]; ok {
			continue
		}
		seen[idx] = struct{}{}
		indices = append(indices, idx)
	}
	sort.Slice(indices, func(i, j int) bool { return indices[i] < indices[j] })
	return indices
}

func (m *Manager) lockWorkspacePaths(names ...string) func() {
	indices := m.workspacePathLockIndices(names...)
	for _, idx := range indices {
		m.writePathLocks[idx].Lock()
	}
	return func() {
		for i := len(indices) - 1; i >= 0; i-- {
			m.writePathLocks[indices[i]].Unlock()
		}
	}
}

func (m *Manager) writeFileAtomicMeta(ctx context.Context, rel string, src io.Reader, maxSize int64, exclusive bool, meta *atomicFileMeta) (int64, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return 0, err
	}
	unlockPaths := m.lockWorkspacePaths(name)
	defer unlockPaths()
	return m.writeFileAtomicMetaLocked(ctx, rel, name, src, maxSize, exclusive, meta)
}

func (m *Manager) writeFileAtomicMetaLocked(ctx context.Context, rel, name string, src io.Reader, maxSize int64, exclusive bool, meta *atomicFileMeta) (int64, error) {
	if err := m.ensureMountBoundary(name); err != nil {
		return 0, err
	}
	// Reserve quota before streaming. The reservation accounts for the old
	// file size and makes concurrent uploads share the same remaining budget
	// instead of all reading the same cached value.
	reservation, maxSize, err := m.reserveWorkspaceWrite(ctx, rel, maxSize)
	if err != nil {
		return 0, err
	}
	defer reservation.release()
	rootPath := m.workspacePath()
	parent := filepath.Dir(name)
	if parent != "." {
		perm := m.workspaceDirPerm()
		if err := mkdirAllBeneath(rootPath, parent, perm); err != nil {
			return 0, err
		}
	}
	dir, err := openDirBeneath(rootPath, parent)
	if err != nil {
		return 0, err
	}
	defer dir.Close()
	suffix, err := randomToken(8)
	if err != nil {
		return 0, err
	}
	tmpName := ".at-write-" + suffix
	tmpPath := filepath.ToSlash(filepath.Join(parent, tmpName))
	manifestName := "tmp/.at-write-manifest-" + suffix
	if err := m.writeRuntime(manifestName, []byte(tmpPath), 0o600); err != nil {
		slog.Warn("write workspace temp manifest failed", "err", err, "path", tmpPath)
	} else {
		defer func() { _ = m.removeRuntime(manifestName) }()
	}
	createPerm := m.workspaceFilePerm()
	if meta != nil && meta.mode != 0 {
		createPerm = meta.mode.Perm()
	}
	f, err := createFileAt(dir, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, createPerm)
	if err != nil {
		return 0, err
	}
	m.markWriteTemp(tmpPath)
	defer m.clearWriteTemp(tmpPath)
	if meta != nil {
		// Restore ownership and mode on the temporary fd before the rename so
		// old kernels without fchmodat2 still preserve executable and private
		// file bits, and a failure is reported instead of silently dropped.
		if meta.hasOwner && os.Geteuid() == 0 {
			if err := f.Chown(meta.uid, meta.gid); err != nil {
				_ = f.Close()
				_ = unlinkAt(dir, tmpName)
				return 0, fmt.Errorf("restore file owner: %w", err)
			}
		}
		if err := f.Chmod(meta.mode); err != nil {
			_ = f.Close()
			_ = unlinkAt(dir, tmpName)
			return 0, fmt.Errorf("restore file mode: %w", err)
		}
	}
	limited := io.LimitReader(src, maxSize+1)
	n, copyErr := io.Copy(f, ctxReader{ctx: ctx, r: limited})
	if copyErr == nil {
		copyErr = ctx.Err()
	}
	if copyErr == nil && meta != nil {
		// Writing can clear setuid/setgid bits on some filesystems and for
		// non-root callers; restore the recorded mode after the content write.
		copyErr = f.Chmod(meta.mode)
	}
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = unlinkAt(dir, tmpName)
		if copyErr != nil {
			return n, copyErr
		}
		return n, closeErr
	}
	if n > maxSize {
		_ = unlinkAt(dir, tmpName)
		return n, fmt.Errorf("%w: content exceeds %d bytes", ErrFileTooBig, maxSize)
	}
	// Rename and quota commit share quotaScanMu so a concurrent usage scan
	// cannot observe the renamed file before its reservation is committed and
	// count the same bytes twice.
	m.quotaScanMu.Lock()
	if exclusive {
		// Hard-linking the temporary file to the target atomically fails with
		// EEXIST instead of replacing a file that appeared after the caller
		// checked for it.
		if err := linkAt(dir, tmpName, filepath.Base(name)); err != nil {
			m.quotaScanMu.Unlock()
			_ = unlinkAt(dir, tmpName)
			if errors.Is(err, os.ErrExist) {
				return n, ErrAlreadyExists
			}
			return n, err
		}
		_ = unlinkAt(dir, tmpName)
	} else if err := renameAt(dir, tmpName, filepath.Base(name)); err != nil {
		m.quotaScanMu.Unlock()
		_ = unlinkAt(dir, tmpName)
		return n, err
	}
	reservation.commitLocked(n)
	m.quotaScanMu.Unlock()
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
		if err := root.Chmod(cur, perm); err != nil {
			return err
		}
	}
	return nil
}

const maxSessionStorageBytes = 256 << 20

// enforceSessionStorageQuota bounds files written under runtime/sessions,
// which the sandbox can access directly through its mount. The control
// process's workspace quota does not account for these files.
func (m *Manager) enforceSessionStorageQuota() error {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	return m.enforceSessionStorageQuotaLocked(context.Background())
}

// sessionStorageUsage returns total session storage and the subset attributed
// to each valid session directory.
func (m *Manager) sessionStorageUsage(ctx context.Context) (int64, map[string]int64, error) {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return 0, nil, err
	}
	defer root.Close()
	var total int64
	per := make(map[string]int64)
	entries := 0
	err = walkRoot(ctx, root, "sessions", func(p string, d fs.DirEntry) error {
		entries++
		if entries > maxRuntimeScanEntries {
			return ErrUsageScanTruncated
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		rest := strings.TrimPrefix(p, "sessions/")
		if i := strings.IndexByte(rest, '/'); i > 0 {
			if id := rest[:i]; sessionIDPattern.MatchString(id) {
				per[id] += info.Size()
			}
		}
		return nil
	})
	if errors.Is(err, ErrUsageScanTruncated) {
		return 0, nil, fmt.Errorf("%w: runtime sessions contain too many entries", ErrQuotaExceeded)
	}
	return total, per, err
}

func (m *Manager) sessionStorageOverLimitLocked(ctx context.Context, currentID string) (bool, int64, map[string]int64, error) {
	total, per, err := m.sessionStorageUsage(ctx)
	if err != nil {
		return false, 0, nil, err
	}
	m.sessionQuotaMu.Lock()
	m.sessionQuotaUsed = total
	m.sessionQuotaAt = time.Now()
	m.sessionQuotaValid = total <= maxSessionStorageBytes*9/10
	m.sessionQuotaMu.Unlock()
	return total > maxSessionStorageBytes, total, per, nil
}

// reclaimSessionStorageLocked removes files that cannot belong to a session
// and truncates session output files, largest first, until the runtime session
// budget is satisfied. It keeps registered shells alive.
func (m *Manager) reclaimSessionStorageLocked(ctx context.Context) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	type outFile struct {
		path string
		size int64
	}
	var outs []outFile
	if err := walkRoot(ctx, root, "sessions", func(p string, d fs.DirEntry) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		rel := strings.TrimPrefix(p, "sessions/")
		parts := strings.Split(rel, "/")
		if len(parts) < 2 {
			// Files directly under sessions/ or invalid top-level entries
			// cannot belong to a valid session directory.
			if len(parts) == 1 && sessionIDPattern.MatchString(parts[0]) && d.IsDir() {
				return nil
			}
			return removeAllContext(ctx, root, p)
		}
		if !sessionIDPattern.MatchString(parts[0]) {
			if d.IsDir() {
				if err := removeAllContext(ctx, root, p); err != nil {
					return err
				}
				return fs.SkipDir
			}
			return removeAllContext(ctx, root, p)
		}
		if d.IsDir() {
			if len(parts) > 2 {
				if err := removeAllContext(ctx, root, p); err != nil {
					return err
				}
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return root.Remove(p)
		}
		name := parts[1]
		switch name {
		case "in":
			return nil
		case "out":
			info, ierr := d.Info()
			if ierr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				outs = append(outs, outFile{path: p, size: info.Size()})
			}
			return nil
		case "owner", "shell.pid", "keep.pid":
			info, ierr := d.Info()
			if ierr == nil && info.Size() <= 4096 {
				return nil
			}
			return root.Remove(p)
		default:
			return root.Remove(p)
		}
	}); err != nil {
		return err
	}
	// Drop session output while preserving the open file inode used by the
	// shell's append redirection. Truncate the largest outputs first.
	sort.Slice(outs, func(i, j int) bool { return outs[i].size > outs[j].size })
	total, _, err := m.sessionStorageUsage(ctx)
	if err != nil {
		return err
	}
	for _, f := range outs {
		if total <= maxSessionStorageBytes {
			break
		}
		file, _, oerr := openRegularFileNoSymlinks(root, f.path, os.O_WRONLY)
		if oerr != nil {
			continue
		}
		if terr := file.Truncate(0); terr == nil {
			total -= f.size
		}
		_ = file.Close()
	}
	m.invalidateSessionQuota()
	return nil
}

// enforceSessionStorageQuotaLocked checks session runtime storage while the
// caller already holds lifecycle.RLock (for example ExecSession's polling
// loop). It must not re-acquire the lifecycle lock.
func (m *Manager) enforceSessionStorageQuotaLocked(ctx context.Context) error {
	m.sessionQuotaMu.Lock()
	if m.sessionQuotaValid && time.Since(m.sessionQuotaAt) < workspaceUsageCacheTTL &&
		m.sessionQuotaUsed <= maxSessionStorageBytes*9/10 {
		used := m.sessionQuotaUsed
		m.sessionQuotaMu.Unlock()
		if used > maxSessionStorageBytes {
			return fmt.Errorf("%w: runtime sessions exceed %d bytes", ErrQuotaExceeded, maxSessionStorageBytes)
		}
		return nil
	}
	m.sessionQuotaMu.Unlock()
	over, _, per, err := m.sessionStorageOverLimitLocked(ctx, "")
	if err != nil {
		return err
	}
	if !over {
		return nil
	}
	if rerr := m.reclaimSessionStorageLocked(ctx); rerr != nil {
		return fmt.Errorf("%w: reclaim runtime sessions: %v", ErrQuotaExceeded, rerr)
	}
	_ = per
	return fmt.Errorf("%w: runtime sessions exceed %d bytes", ErrQuotaExceeded, maxSessionStorageBytes)
}

// enforceSessionStorageQuotaFor checks the global budget but only fails the
// caller's session when that session itself is over budget; other sessions are
// reclaimed instead of being failed or closed indiscriminately.
func (m *Manager) enforceSessionStorageQuotaFor(ctx context.Context, sessionID string) error {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	return m.enforceSessionStorageQuotaForLocked(ctx, sessionID)
}

func (m *Manager) enforceSessionStorageQuotaForLocked(ctx context.Context, sessionID string) error {
	over, _, per, err := m.sessionStorageOverLimitLocked(ctx, sessionID)
	if err != nil {
		return err
	}
	if !over {
		return nil
	}
	ownOver := per[sessionID] > maxSessionStorageBytes
	if rerr := m.reclaimSessionStorageLocked(ctx); rerr != nil {
		if ownOver {
			return fmt.Errorf("%w: reclaim runtime sessions: %v", ErrQuotaExceeded, rerr)
		}
		return rerr
	}
	if ownOver {
		return fmt.Errorf("%w: runtime session %s exceeds %d bytes", ErrQuotaExceeded, sessionID, maxSessionStorageBytes)
	}
	return nil
}

func (m *Manager) invalidateSessionQuota() {
	m.sessionQuotaMu.Lock()
	m.sessionQuotaValid = false
	m.sessionQuotaMu.Unlock()
}

// cleanupStaleRuntimeTemps removes temporary files left behind by a crash
// during atomic writes. They are never valid control files.
func (m *Manager) cleanupStaleRuntimeTemps(ctx context.Context, olderThan time.Duration) {
	if olderThan <= 0 {
		return
	}
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	root, err := m.openRuntimeRoot()
	if err != nil {
		return
	}
	defer root.Close()
	cutoff := time.Now().Add(-olderThan)
	for _, dir := range []string{"jobs", "sessions", "tmp"} {
		_ = walkRoot(ctx, root, dir, func(p string, d fs.DirEntry) error {
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".at-write-manifest-") {
				return nil
			}
			if !strings.HasPrefix(name, ".at-write-") &&
				!strings.HasPrefix(name, ".at-runtime-") &&
				!strings.HasPrefix(name, ".status-") {
				return nil
			}
			info, err := d.Info()
			if err == nil && info.ModTime().Before(cutoff) {
				_ = root.Remove(p)
			}
			return nil
		})
	}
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
	f, _, err := openRegularFileNoSymlinks(root, name, os.O_RDONLY)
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
func (m *Manager) runtimeWriteParentPerm(parent string) os.FileMode {
	parent = filepath.ToSlash(parent)
	if i := strings.IndexByte(parent, '/'); i >= 0 {
		parent = parent[:i]
	}
	switch parent {
	case "jobs", "sessions", "transfers", "tmp":
		return m.runtimeSubdirPerm(parent)
	default:
		return m.runtimeDirPerm()
	}
}

func (m *Manager) writeRuntime(name string, data []byte, perm os.FileMode) error {
	if err := m.ensureRuntimeDirs(); err != nil {
		return err
	}
	rootPath := m.runtimeRootDir()
	parent := filepath.Dir(name)
	if err := mkdirAllBeneathNoSymlinks(rootPath, parent, m.runtimeWriteParentPerm(parent)); err != nil {
		return err
	}
	dir, err := openDirBeneathNoSymlinks(rootPath, parent)
	if err != nil {
		return err
	}
	defer dir.Close()
	suffix, err := randomToken(8)
	if err != nil {
		return err
	}
	tmpName := ".at-runtime-" + suffix
	f, err := createFileAt(dir, tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = unlinkAt(dir, tmpName)
		if writeErr != nil {
			return writeErr
		}
		return closeErr
	}
	if err := renameAt(dir, tmpName, filepath.Base(name)); err != nil {
		_ = unlinkAt(dir, tmpName)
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

func (m *Manager) removeRuntimeAllContext(ctx context.Context, name string) error {
	root, err := m.openRuntimeRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	return removeAllContext(ctx, root, name)
}
