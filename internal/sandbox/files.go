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
	root, err := filepath.Abs(m.cfg.SandboxWorkspace)
	if err != nil {
		return "", err
	}
	rel = strings.TrimSpace(rel)
	rel = strings.TrimPrefix(rel, "/workspace")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		rel = "."
	}
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", ErrPathEscape
	}
	abs := filepath.Join(root, clean)
	if !within(root, abs) {
		return "", ErrPathEscape
	}
	// Reject symlink escapes for existing paths and for the nearest existing parent.
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		if !within(root, resolved) {
			return "", ErrPathEscape
		}
	} else if resolvedParent, perr := filepath.EvalSymlinks(filepath.Dir(abs)); perr == nil {
		if !within(root, resolvedParent) {
			return "", ErrPathEscape
		}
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

// ListDir lists a workspace directory.
func (m *Manager) ListDir(rel string) ([]FileEntry, error) {
	abs, err := m.Resolve(rel)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotExist
		}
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
	abs, err := m.Resolve(rel)
	if err != nil {
		return "", false, 0, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, 0, ErrNotExist
		}
		return "", false, 0, err
	}
	if info.IsDir() {
		return "", false, 0, ErrIsDir
	}
	if maxBytes <= 0 {
		maxBytes = 256 << 10
	}
	f, err := os.Open(abs)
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
	abs, err := m.Resolve(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o777); err != nil {
		return err
	}
	return os.WriteFile(abs, []byte(content), 0o644)
}

// EditFile replaces text in a file. When replaceAll is false, old must be unique.
func (m *Manager) EditFile(rel, old, replacement string, replaceAll bool) (int, error) {
	if old == "" {
		return 0, errors.New("old string must not be empty")
	}
	abs, err := m.Resolve(rel)
	if err != nil {
		return 0, err
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotExist
		}
		return 0, err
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
	return count, os.WriteFile(abs, []byte(text), 0o644)
}

// MoveFile moves or renames a workspace entry.
func (m *Manager) MoveFile(src, dst string) error {
	absSrc, err := m.Resolve(src)
	if err != nil {
		return err
	}
	absDst, err := m.Resolve(dst)
	if err != nil {
		return err
	}
	if _, err := os.Stat(absSrc); err != nil {
		if os.IsNotExist(err) {
			return ErrNotExist
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absDst), 0o777); err != nil {
		return err
	}
	return os.Rename(absSrc, absDst)
}

// Delete removes a workspace file or directory.
func (m *Manager) Delete(rel string) error {
	abs, err := m.Resolve(rel)
	if err != nil {
		return err
	}
	root, _ := filepath.Abs(m.cfg.SandboxWorkspace)
	if abs == root {
		return errors.New("refusing to delete the workspace root")
	}
	return os.RemoveAll(abs)
}

// Stat returns metadata for a path.
func (m *Manager) Stat(rel string) (*FileEntry, error) {
	abs, err := m.Resolve(rel)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotExist
		}
		return nil, err
	}
	return &FileEntry{
		Name: info.Name(), Path: m.relOf(abs), IsDir: info.IsDir(), Size: info.Size(),
		Mode: info.Mode().String(), ModTime: info.ModTime().Unix(),
	}, nil
}
