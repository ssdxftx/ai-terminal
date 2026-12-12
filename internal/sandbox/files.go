package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	maxWorkspaceScanEntries = 200000
	workspaceUsageCacheTTL  = 5 * time.Second
)

var (
	ErrPathEscape    = errors.New("path escapes the workspace")
	ErrIsDir         = errors.New("path is a directory")
	ErrNotExist      = errors.New("file does not exist")
	ErrNotRegular    = errors.New("path is not a regular file")
	ErrFileTooBig    = errors.New("file exceeds the size limit")
	ErrAlreadyExists = errors.New("file already exists")
	ErrPathTooLong   = errors.New("path is too long")
	// ErrCrossDevice prevents recursive workspace operations from following a
	// nested bind mount or another filesystem.
	ErrCrossDevice = errors.New("refusing to cross a filesystem boundary")
)

// FileEntry describes a workspace entry.
type FileEntry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`
	ModTime int64  `json:"mod_time"`
}

// resolve maps a user supplied path to an absolute host path inside the workspace.
func (m *Manager) resolve(rel string) (string, error) {
	clean, err := normalizeRel(rel)
	if err != nil {
		return "", err
	}
	root := m.workspacePath()
	if clean == "." {
		return root, nil
	}
	abs := filepath.Join(root, clean)
	if !within(root, abs) {
		return "", ErrPathEscape
	}
	return abs, nil
}

func within(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && rel != "..")
}

// ensureMountBoundary rejects a path that is inside a bind mount nested below
// the workspace. The workspace root itself is allowed to be a mount.
func (m *Manager) ensureMountBoundary(name string) error {
	mounts, err := mountPointsChecked()
	if err != nil {
		return fmt.Errorf("read mount table: %w", err)
	}
	root := m.workspacePath()
	if mountWithinWorkspace(mounts, root, filepath.Join(root, name)) {
		return ErrCrossDevice
	}
	return nil
}

func statDevice(info os.FileInfo) (uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

func sameDevice(a, b os.FileInfo) bool {
	ad, okA := statDevice(a)
	bd, okB := statDevice(b)
	return okA && okB && ad == bd
}

func (m *Manager) relOf(abs string) string {
	root, _ := filepath.Abs(m.cfg.SandboxWorkspace)
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." {
		return "/"
	}
	return "/" + filepath.ToSlash(rel)
}

// ListDir lists a workspace directory, capped at maxDirEntries entries. The
// boolean reports whether the listing was truncated.
func (m *Manager) ListDir(rel string) ([]FileEntry, bool, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, false, err
	}
	if err := m.ensureMountBoundary(name); err != nil {
		return nil, false, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	dir, err := openDirFile(root, name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, ErrNotExist
		}
		return nil, false, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	truncated := len(entries) > maxDirEntries
	if truncated {
		entries = entries[:maxDirEntries]
	}
	out := make([]FileEntry, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		// Follow symlinked directories that stay inside the workspace so the
		// listing matches openDirFile, which permits entering them.
		if info.Mode()&os.ModeSymlink != 0 {
			if target, terr := root.Stat(filepath.Join(name, e.Name())); terr == nil {
				info = target
			}
		}
		entryPath := "/" + e.Name()
		if name != "." {
			entryPath = "/" + filepath.ToSlash(name) + "/" + e.Name()
		}
		out = append(out, FileEntry{
			Name:    e.Name(),
			Path:    entryPath,
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			Mode:    info.Mode().String(),
			ModTime: info.ModTime().Unix(),
		})
	}
	return out, truncated, nil
}

// ReadFile reads a workspace file, returning at most maxBytes.
func (m *Manager) ReadFile(rel string, maxBytes int64) (string, bool, int64, error) {
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	if maxBytes > maxReadBytes {
		maxBytes = maxReadBytes
	}
	f, info, err := m.Open(rel)
	if err != nil {
		return "", false, 0, err
	}
	defer f.Close()
	readSize := maxBytes
	if info.Size() < readSize {
		readSize = info.Size()
	}
	if readSize < 0 {
		readSize = 0
	}
	buf := make([]byte, readSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return "", false, info.Size(), err
	}
	// Re-stat after reading so concurrent growth/shrinkage is reflected in
	// both the size and the truncated flag.
	finalSize := info.Size()
	if st, serr := f.Stat(); serr == nil {
		finalSize = st.Size()
	}
	truncated := finalSize > int64(n)
	return string(buf[:n]), truncated, finalSize, nil
}

// WriteFile writes content to a workspace file, creating parent directories.
func (m *Manager) WriteFile(rel, content string) error {
	if int64(len(content)) > maxWriteBytes {
		return fmt.Errorf("content exceeds %d bytes", maxWriteBytes)
	}
	_, err := m.writeFileAtomic(rel, strings.NewReader(content), maxWriteBytes, false)
	return err
}

// WriteFileFrom streams content into a workspace file with a hard size limit.
func (m *Manager) WriteFileFrom(rel string, src io.Reader, maxBytes int64) (int64, error) {
	if maxBytes <= 0 {
		maxBytes = maxWriteBytes
	}
	return m.writeFileAtomic(rel, src, maxBytes, false)
}

// WriteFileFromExclusive streams a new file and refuses to replace an existing
// path. It is used by upload URLs that were signed without fs_write access.
func (m *Manager) WriteFileFromExclusive(rel string, src io.Reader, maxBytes int64) (int64, error) {
	if maxBytes <= 0 {
		maxBytes = maxWriteBytes
	}
	return m.writeFileAtomic(rel, src, maxBytes, true)
}

// WorkspaceUsage returns the total size of regular files in the workspace.
func (m *Manager) WorkspaceUsage(ctx context.Context) (int64, error) {
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	mounts, err := mountPointsChecked()
	if err != nil {
		return 0, fmt.Errorf("read mount table: %w", err)
	}
	canonicalRoot := canonicalMountPath(root.Name())
	var total int64
	entries := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p != "." {
			entries++
			if entries > maxWorkspaceScanEntries {
				return errors.New("workspace contains too many entries to measure")
			}
			if isMountPoint(mounts, filepath.Join(canonicalRoot, filepath.FromSlash(p))) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// cachedWorkspaceUsage amortizes the full workspace walk across a burst of
// writes. API writes adjust the cached total by their exact delta; changes made
// by commands are picked up when the short TTL expires.
func (m *Manager) cachedWorkspaceUsage(ctx context.Context) (int64, error) {
	m.quotaScanMu.Lock()
	defer m.quotaScanMu.Unlock()
	return m.cachedWorkspaceUsageLocked(ctx)
}

func (m *Manager) cachedWorkspaceUsageLocked(ctx context.Context) (int64, error) {
	m.quotaMu.Lock()
	if m.quotaValid && time.Since(m.quotaAt) < workspaceUsageCacheTTL {
		used := m.quotaUsage
		m.quotaMu.Unlock()
		return used, nil
	}
	m.quotaMu.Unlock()
	used, err := m.WorkspaceUsage(ctx)
	if err != nil {
		return 0, err
	}
	m.quotaMu.Lock()
	m.quotaUsage = used
	m.quotaAt = time.Now()
	m.quotaValid = true
	m.quotaMu.Unlock()
	return used, nil
}

type workspaceReservation struct {
	m       *Manager
	size    int64
	oldSize int64
	enabled bool
	done    bool
}

// reserveWorkspaceWrite reserves quota before an upload starts. Serializing
// the scan and reservation with quotaScanMu makes concurrent API writes see
// each other's reservations; adjustments by commands are still picked up when
// the short usage cache expires.
func (m *Manager) reserveWorkspaceWrite(ctx context.Context, rel string, limit int64) (*workspaceReservation, int64, error) {
	r := &workspaceReservation{m: m}
	if m.cfg.WorkspaceQuota <= 0 {
		return r, limit, nil
	}
	m.quotaScanMu.Lock()
	defer m.quotaScanMu.Unlock()
	used, err := m.cachedWorkspaceUsageLocked(ctx)
	if err != nil {
		return nil, 0, err
	}
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, 0, err
	}
	oldSize := int64(0)
	if root, rerr := m.openWorkspaceRoot(); rerr == nil {
		if st, serr := root.Lstat(name); serr == nil && st.Mode().IsRegular() {
			oldSize = st.Size()
		}
		_ = root.Close()
	}
	m.quotaMu.Lock()
	reserved := m.quotaReserved
	m.quotaMu.Unlock()
	available := m.cfg.WorkspaceQuota - used + oldSize - reserved
	if available <= 0 {
		return nil, 0, errors.New("workspace quota exceeded")
	}
	allowed := limit
	if allowed <= 0 || allowed > available {
		allowed = available
	}
	m.quotaMu.Lock()
	m.quotaReserved += allowed
	m.quotaMu.Unlock()
	r.size = allowed
	r.oldSize = oldSize
	r.enabled = true
	return r, allowed, nil
}

func (r *workspaceReservation) commit(n int64) {
	if r == nil || !r.enabled || r.done {
		return
	}
	r.done = true
	r.m.quotaScanMu.Lock()
	defer r.m.quotaScanMu.Unlock()
	r.m.quotaMu.Lock()
	defer r.m.quotaMu.Unlock()
	r.m.quotaReserved -= r.size
	if r.m.quotaReserved < 0 {
		r.m.quotaReserved = 0
	}
	if r.m.quotaValid {
		r.m.quotaUsage += n - r.oldSize
		if r.m.quotaUsage < 0 {
			r.m.quotaUsage = 0
		}
	}
}

func (r *workspaceReservation) release() {
	if r == nil || !r.enabled || r.done {
		return
	}
	r.done = true
	r.m.quotaScanMu.Lock()
	defer r.m.quotaScanMu.Unlock()
	r.m.quotaMu.Lock()
	r.m.quotaReserved -= r.size
	if r.m.quotaReserved < 0 {
		r.m.quotaReserved = 0
	}
	r.m.quotaMu.Unlock()
}

// enforceWorkspaceQuota checks the workspace after a command has finished.
// Application-level reservations cannot stop a shell from writing directly, so
// the control process at least refuses to report success once the configured
// quota has been exceeded.
func (m *Manager) enforceWorkspaceQuota() error {
	if m.cfg.WorkspaceQuota <= 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	used, err := m.WorkspaceUsage(ctx)
	if err != nil {
		return fmt.Errorf("measure workspace usage: %w", err)
	}
	m.invalidateWorkspaceUsage()
	if used > m.cfg.WorkspaceQuota {
		return fmt.Errorf("workspace quota exceeded: %d > %d bytes", used, m.cfg.WorkspaceQuota)
	}
	return nil
}

func (m *Manager) invalidateWorkspaceUsage() {
	m.quotaScanMu.Lock()
	m.quotaMu.Lock()
	m.quotaValid = false
	m.quotaMu.Unlock()
	m.quotaScanMu.Unlock()
}

// EditFile replaces text in a file. When replaceAll is false, old must be unique.
func (m *Manager) EditFile(rel, old, replacement string, replaceAll bool) (int, error) {
	if old == "" {
		return 0, errors.New("old string must not be empty")
	}
	name, err := normalizeRel(rel)
	if err != nil {
		return 0, err
	}
	if err := m.ensureMountBoundary(name); err != nil {
		return 0, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	f, info, err := openRegularFile(root, name, os.O_RDONLY)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotExist
		}
		return 0, err
	}
	defer f.Close()
	if info.Size() > maxEditBytes {
		return 0, fmt.Errorf("file exceeds %d bytes; use fs_write or split the edit", maxEditBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxEditBytes+1))
	if err != nil {
		return 0, err
	}
	if int64(len(data)) > maxEditBytes {
		return 0, fmt.Errorf("file exceeds %d bytes; use fs_write or split the edit", maxEditBytes)
	}

	text := string(data)
	count := strings.Count(text, old)
	if count == 0 {
		return 0, fmt.Errorf("old string not found in %s", rel)
	}
	if !replaceAll && count > 1 {
		return 0, fmt.Errorf("old string appears %d times; provide more context or set replace_all", count)
	}
	if replaceAll {
		text = strings.ReplaceAll(text, old, replacement)
	} else {
		text = strings.Replace(text, old, replacement, 1)
		count = 1
	}
	if int64(len(text)) > maxEditBytes {
		return 0, fmt.Errorf("edited file exceeds %d bytes", maxEditBytes)
	}
	if _, err = m.writeFileAtomic(rel, strings.NewReader(text), maxEditBytes, false); err != nil {
		return 0, err
	}
	// Atomic replacement creates a new file. Restore the original mode and
	// ownership so scripts keep their executable bit and private files stay
	// private.
	_ = root.Chmod(name, info.Mode().Perm())
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = root.Chown(name, int(st.Uid), int(st.Gid))
	}
	return count, nil
}

// MoveFile moves or renames a workspace entry.
func (m *Manager) MoveFile(src, dst string) error {
	srcName, err := normalizeRel(src)
	if err != nil {
		return err
	}
	dstName, err := normalizeRel(dst)
	if err != nil {
		return err
	}
	mounts, err := mountPointsChecked()
	if err != nil {
		return fmt.Errorf("read mount table: %w", err)
	}
	rootPath := m.workspacePath()
	canonicalRoot := canonicalMountPath(rootPath)
	for _, name := range []string{srcName, dstName} {
		abs := filepath.Join(canonicalRoot, name)
		if mountWithinCanonical(mounts, canonicalRoot, abs) {
			return ErrCrossDevice
		}
	}
	if srcName != "." && hasMountAtOrBelow(mounts, filepath.Join(canonicalRoot, srcName)) {
		return ErrCrossDevice
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if _, err := root.Lstat(srcName); err != nil {
		if os.IsNotExist(err) {
			return ErrNotExist
		}
		return err
	}
	if parent := filepath.Dir(dstName); parent != "." {
		perm := m.workspaceDirPerm()
		if err := root.MkdirAll(parent, perm.Perm()); err != nil {
			return err
		}
		if err := root.Chmod(parent, perm); err != nil {
			return err
		}
	}
	if err := root.Rename(srcName, dstName); err != nil {
		return err
	}
	// Renaming over an existing destination changes the total size.
	m.invalidateWorkspaceUsage()
	return nil
}

// Delete removes a workspace file or directory.
func (m *Manager) Delete(rel string) error {
	return m.DeleteContext(context.Background(), rel)
}

// DeleteContext removes a workspace entry and stops when ctx is canceled.
func (m *Manager) DeleteContext(ctx context.Context, rel string) error {
	name, err := normalizeRel(rel)
	if err != nil {
		return err
	}
	if name == "." {
		return errors.New("refusing to delete the workspace root")
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	if err := removeAllContext(ctx, root, name); err != nil {
		return err
	}
	m.invalidateWorkspaceUsage()
	return nil
}

func removeAllContext(ctx context.Context, root *os.Root, name string) error {
	mounts, err := mountPointsChecked()
	if err != nil {
		return fmt.Errorf("read mount table: %w", err)
	}
	return removeAllContextMounts(ctx, root, name, mounts)
}

func removeAllContextMounts(ctx context.Context, root *os.Root, name string, mounts map[string]struct{}) error {
	return removeAllContextMountsCanonical(ctx, root, name, mounts, canonicalMountPath(root.Name()))
}

func removeAllContextMountsCanonical(ctx context.Context, root *os.Root, name string, mounts map[string]struct{}, canonicalRoot string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if name != "." {
		abs := filepath.Join(canonicalRoot, name)
		if mountWithinCanonical(mounts, canonicalRoot, abs) || hasMountAtOrBelow(mounts, abs) {
			return ErrCrossDevice
		}
	}
	rootInfo, err := root.Lstat(".")
	if err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !sameDevice(rootInfo, info) {
		return ErrCrossDevice
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return root.Remove(name)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := openDirFile(root, name)
		if err != nil {
			return err
		}
		entries, readErr := d.ReadDir(256)
		closeErr := d.Close()
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(entries) == 0 {
			return root.Remove(name)
		}
		for _, e := range entries {
			if err := removeAllContextMountsCanonical(ctx, root, filepath.Join(name, e.Name()), mounts, canonicalRoot); err != nil {
				return err
			}
		}
	}
}

// Stat returns metadata for a path.
func (m *Manager) Stat(rel string) (*FileEntry, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, err
	}
	if err := m.ensureMountBoundary(name); err != nil {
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
	abs, _ := m.resolve(rel)
	return &FileEntry{
		Name: info.Name(), Path: m.relOf(abs), IsDir: info.IsDir(), Size: info.Size(),
		Mode: info.Mode().String(), ModTime: info.ModTime().Unix(),
	}, nil
}
