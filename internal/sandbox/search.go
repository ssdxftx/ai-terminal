package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxSearchFileBytes = 2 << 20
	maxSearchLineBytes = 1 << 20
)

// SearchHit is one matching line from a workspace search.
type SearchHit struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Search walks the workspace and returns lines matching pattern.
func (m *Manager) Search(ctx context.Context, rel, pattern, glob string, caseSensitive bool, max int) ([]SearchHit, bool, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, false, errors.New("pattern is required")
	}
	expr := pattern
	if !caseSensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, false, fmt.Errorf("invalid pattern: %w", err)
	}
	root, err := m.Resolve(rel)
	if err != nil {
		return nil, false, err
	}
	info, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, ErrNotExist
		}
		return nil, false, err
	}
	if max <= 0 || max > 500 {
		max = 100
	}
	var hits []SearchHit
	truncated := false
	searchFile := func(path string) (bool, error) {
		st, err := os.Stat(path)
		if err != nil || st.Size() > maxSearchFileBytes {
			return true, nil
		}
		head, err := os.Open(path)
		if err != nil {
			return true, nil
		}
		buf := make([]byte, 8192)
		n, _ := head.Read(buf)
		_ = head.Close()
		if bytes.Contains(buf[:n], []byte{0}) {
			return true, nil
		}
		f, err := os.Open(path)
		if err != nil {
			return true, nil
		}
		defer f.Close()
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), maxSearchLineBytes)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				hits = append(hits, SearchHit{Path: m.relOf(path), Line: lineNo, Text: line})
				if len(hits) >= max {
					truncated = true
					return false, nil
				}
			}
		}
		return true, nil
	}
	if !info.IsDir() {
		if _, err := searchFile(root); err != nil {
			return nil, false, err
		}
		return hits, truncated, nil
	}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".sessions", ".transfers":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if glob != "" {
			if ok, _ := filepath.Match(glob, d.Name()); !ok {
				return nil
			}
		}
		cont, _ := searchFile(path)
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
