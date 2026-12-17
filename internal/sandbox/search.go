package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxSearchFileBytes    = 2 << 20
	maxSearchLineBytes    = 1 << 20
	maxSearchTextBytes    = 512
	maxSearchResultBytes  = 2 << 20
	maxSearchFiles        = 20000
	maxSearchEntries      = 100000
	maxSearchTotalBytes   = 256 << 20
	maxSearchPatternBytes = 4 << 10
	maxSearchGlobBytes    = 1 << 10
)

// SearchHit is one matching line from a workspace search.
type SearchHit struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type searchLimits struct {
	totalBytes int64
	files      int
	entries    int
	lineBytes  int
}

func defaultSearchLimits() searchLimits {
	return searchLimits{
		totalBytes: maxSearchTotalBytes,
		files:      maxSearchFiles,
		entries:    maxSearchEntries,
		lineBytes:  maxSearchLineBytes,
	}
}

// Search walks the workspace and returns lines matching pattern.
func (m *Manager) Search(ctx context.Context, rel, pattern, glob string, caseSensitive bool, max int) ([]SearchHit, bool, error) {
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	return m.search(ctx, rel, pattern, glob, caseSensitive, max, defaultSearchLimits())
}

func (m *Manager) search(ctx context.Context, rel, pattern, glob string, caseSensitive bool, max int, limits searchLimits) ([]SearchHit, bool, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, false, errors.New("pattern is required")
	}
	if len(pattern) > maxSearchPatternBytes {
		return nil, false, fmt.Errorf("pattern exceeds %d bytes", maxSearchPatternBytes)
	}
	if len(glob) > maxSearchGlobBytes {
		return nil, false, fmt.Errorf("glob exceeds %d bytes", maxSearchGlobBytes)
	}
	expr := pattern
	if !caseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, false, fmt.Errorf("invalid pattern: %w", err)
	}
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, false, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	mounts, err := mountPointsChecked()
	if err != nil {
		return nil, false, fmt.Errorf("read mount table: %w", err)
	}
	canonicalRoot := canonicalMountPath(root.Name())
	target, err := mountBoundaryTarget(mounts, canonicalRoot, name, false)
	if err != nil {
		return nil, false, err
	}
	name, err = filepath.Rel(canonicalRoot, target)
	if err != nil {
		return nil, false, err
	}
	info, err := root.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, ErrNotExist
		}
		return nil, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, false, ErrNotRegular
	}
	if max <= 0 || max > 500 {
		max = 100
	}
	if glob != "" {
		if _, err := filepath.Match(glob, "x"); err != nil {
			return nil, false, fmt.Errorf("invalid glob: %w", err)
		}
	}
	var hits []SearchHit
	truncated := false
	resultBytes := 0
	scannedFiles := 0
	scannedEntries := 0
	scannedBytes := int64(0)
	// Reuse the scanner's initial buffer across files. Allocating a fresh
	// 64 KiB buffer for every one of up to 20,000 files dominates search
	// allocations on small-file trees.
	scanBuf := make([]byte, 64*1024)
	searchFile := func(p string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if scannedFiles >= limits.files || scannedBytes >= limits.totalBytes {
			truncated = true
			return false, nil
		}
		f, fi, err := openRegularFile(root, filepath.FromSlash(p), os.O_RDONLY)
		if err != nil {
			return true, nil
		}
		defer f.Close()
		if !fi.Mode().IsRegular() {
			return true, nil
		}
		// Charge only bytes actually read. Charging the full file size before
		// the read made the current file consume its own budget twice.
		scannedFiles++
		if scannedFiles > limits.files || scannedBytes >= limits.totalBytes {
			truncated = true
			return false, nil
		}
		if fi.Size() > maxSearchFileBytes {
			return true, nil
		}
		remaining := int64(maxSearchFileBytes)
		if left := limits.totalBytes - scannedBytes; left < remaining {
			remaining = left
		}
		if remaining <= 0 {
			truncated = true
			return false, nil
		}
		cr := &countingReader{r: io.LimitReader(f, remaining+1)}
		defer func() { scannedBytes += cr.n }()
		var head [8192]byte
		n, _ := cr.Read(head[:])
		if bytes.Contains(head[:n], []byte{0}) {
			return true, nil
		}
		var src io.Reader = cr
		if n > 0 {
			src = io.MultiReader(bytes.NewReader(head[:n]), cr)
		}
		scanner := bufio.NewScanner(src)
		scanner.Buffer(scanBuf[:0], limits.lineBytes)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			if lineNo%256 == 0 {
				if err := ctx.Err(); err != nil {
					return false, err
				}
			}
			line := scanner.Text()
			if re.MatchString(line) {
				if len(line) > maxSearchTextBytes {
					line = truncateUTF8(line, maxSearchTextBytes) + "..."
					truncated = true
				}
				resultBytes += len(line) + len(p) + 24
				if resultBytes > maxSearchResultBytes {
					truncated = true
					return false, nil
				}
				hits = append(hits, SearchHit{Path: displayPath(p), Line: lineNo, Text: line})
				if len(hits) >= max {
					truncated = true
					return false, nil
				}
			}
		}
		if cr.n > remaining {
			truncated = true
			return false, nil
		}
		if err := scanner.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				// A single very long line should only skip this file. Stopping
				// the whole walk would let one file hide every later match.
				truncated = true
				return true, nil
			}
			return false, err
		}
		return true, nil
	}
	if !info.IsDir() {
		if glob != "" {
			if ok, _ := filepath.Match(glob, filepath.Base(name)); !ok {
				return nil, false, nil
			}
		}
		scannedEntries = 1
		if _, err := searchFile(name); err != nil {
			return nil, false, err
		}
		return hits, truncated, nil
	}
	err = walkRoot(ctx, root, name, func(p string, d fs.DirEntry) error {
		if isMountPoint(mounts, filepath.Join(canonicalRoot, filepath.FromSlash(p))) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		scannedEntries++
		if scannedEntries > limits.entries {
			truncated = true
			return io.EOF
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules":
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if glob != "" {
			if ok, _ := filepath.Match(glob, d.Name()); !ok {
				return nil
			}
		}
		cont, err := searchFile(p)
		if err != nil {
			return err
		}
		if !cont {
			return io.EOF
		}
		return nil
	})
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, err
	}
	return hits, truncated, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func displayPath(p string) string {
	p = filepath.ToSlash(p)
	if p == "." || p == "" {
		return "/"
	}
	return "/" + strings.TrimPrefix(p, "/")
}
