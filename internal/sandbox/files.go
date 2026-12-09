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
	"time"
)

const (
	maxWorkspaceScanEntries = 200000
	workspaceUsageCacheTTL  = 5 * time.Second
)

var (
	ErrPathEscape = errors.New("path escapes the workspace")
	ErrIsDir      = errors.New("path is a directory")
	ErrNotExist   = errors.New("file does not exist")
	ErrNotRegular = errors.New("path is not a regular file")
	ErrFileTooBig = errors.New("file exceeds the size limit")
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

// Resolve maps a user supplied path to an absolute host path inside the workspace.
func (m *Manager) Resolve(rel string) (string, error) {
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
	truncated := info.Size() > int64(n)
	return string(buf[:n]), truncated, info.Size(), nil
}

// WriteFile writes content to a workspace file, creating parent directories.
func (m *Manager) WriteFile(rel, content string) error {
	if int64(len(content)) > maxWriteBytes {
		return fmt.Errorf("content exceeds %d bytes", maxWriteBytes)
	}
	_, err := m.writeFileAtomic(rel, strings.NewReader(content), maxWriteBytes)
	return err
}

// WriteFileFrom streams content into a workspace file with a hard size limit.
func (m *Manager) WriteFileFrom(rel string, src io.Reader, maxBytes int64) (int64, error) {
	if maxBytes <= 0 {
		maxBytes = maxWriteBytes
	}
	return m.writeFileAtomic(rel, src, maxBytes)
}

// WorkspaceUsage returns the total size of regular files in the workspace.
func (m *Manager) WorkspaceUsage(ctx context.Context) (int64, error) {
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var total int64
	entries := 0
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		entries++
		if entries > maxWorkspaceScanEntries {
			return errors.New("workspace contains too many entries to measure")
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

func (m *Manager) adjustWorkspaceUsage(delta int64) {
	if delta == 0 {
		return
	}
	m.quotaMu.Lock()
	if m.quotaValid {
		m.quotaUsage += delta
		if m.quotaUsage < 0 {
			m.quotaUsage = 0
		}
	}
	m.quotaMu.Unlock()
}

func (m *Manager) invalidateWorkspaceUsage() {
	m.quotaScanMu.Lock()
	m.quotaMu.Lock()
	m.quotaValid = false
	m.quotaMu.Unlock()
	m.quotaScanMu.Unlock()
}

// UploadAllowance returns how many bytes an upload to rel may still write.
func (m *Manager) UploadAllowance(ctx context.Context, rel string) (int64, error) {
	if m.cfg.WorkspaceQuota <= 0 {
		return 1 << 62, nil
	}
	used, err := m.cachedWorkspaceUsage(ctx)
	if err != nil {
		return 0, err
	}
	name, err := normalizeRel(rel)
	if err == nil {
		if root, rerr := m.openWorkspaceRoot(); rerr == nil {
			if st, serr := root.Lstat(name); serr == nil && st.Mode().IsRegular() {
				used -= st.Size()
			}
			_ = root.Close()
		}
	}
	remaining := m.cfg.WorkspaceQuota - used
	if remaining < 0 {
		return 0, nil
	}
	return remaining, nil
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
	_, err = m.writeFileAtomic(rel, strings.NewReader(text), maxEditBytes)
	return count, err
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
		if err := root.MkdirAll(parent, m.workspaceDirPerm().Perm()); err != nil {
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
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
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
			if err := removeAllContext(ctx, root, filepath.Join(name, e.Name())); err != nil {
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
	abs, _ := m.Resolve(rel)
	return &FileEntry{
		Name: info.Name(), Path: m.relOf(abs), IsDir: info.IsDir(), Size: info.Size(),
		Mode: info.Mode().String(), ModTime: info.ModTime().Unix(),
	}, nil
}
