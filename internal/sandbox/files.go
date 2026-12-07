package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrPathEscape = errors.New("path escapes the workspace")
	ErrIsDir      = errors.New("path is a directory")
	ErrNotExist   = errors.New("file does not exist")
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

// ListDir lists a workspace directory, capped at maxDirEntries entries.
func (m *Manager) ListDir(rel string) ([]FileEntry, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := root.Open(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotExist
		}
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxDirEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(entries) > maxDirEntries {
		entries = entries[:maxDirEntries]
	}
	abs, err := m.Resolve(rel)
	if err != nil {
		return nil, err
	}
	out := make([]FileEntry, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		full := filepath.Join(abs, e.Name())
		out = append(out, FileEntry{
			Name:    e.Name(),
			Path:    m.relOf(full),
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			Mode:    info.Mode().String(),
			ModTime: info.ModTime().Unix(),
		})
	}
	return out, nil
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
	buf := make([]byte, maxBytes)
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
	info, err := root.Stat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotExist
		}
		return 0, err
	}
	if info.IsDir() {
		return 0, ErrIsDir
	}
	if info.Size() > maxEditBytes {
		return 0, fmt.Errorf("file exceeds %d bytes; use fs_write or split the edit", maxEditBytes)
	}
	data, err := root.ReadFile(name)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotExist
		}
		return 0, err
	}
	root.Close()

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
		if err := root.MkdirAll(parent, 0o755); err != nil {
			return err
		}
	}
	return root.Rename(srcName, dstName)
}

// Delete removes a workspace file or directory.
func (m *Manager) Delete(rel string) error {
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
	return root.RemoveAll(name)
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
