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
	name, err := normalizeRel(rel)
	if err != nil {
		return nil, false, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return nil, false, err
	}
	defer root.Close()
	info, err := root.Stat(name)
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
	searchFile := func(p string) (bool, error) {
		st, err := root.Stat(filepath.FromSlash(p))
		if err != nil || st.Size() > maxSearchFileBytes {
			return true, nil
		}
		f, err := root.Open(filepath.FromSlash(p))
		if err != nil {
			return true, nil
		}
		defer f.Close()
		head := make([]byte, 8192)
		n, _ := f.Read(head)
		if bytes.Contains(head[:n], []byte{0}) {
			return true, nil
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return true, nil
		}
		scanner := bufio.NewScanner(f)
		scanner.Buffer(make([]byte, 64*1024), maxSearchLineBytes)
		lineNo := 0
		for scanner.Scan() {
			lineNo++
			line := scanner.Text()
			if re.MatchString(line) {
				hits = append(hits, SearchHit{Path: displayPath(p), Line: lineNo, Text: line})
				if len(hits) >= max {
					truncated = true
					return false, nil
				}
			}
		}
		return true, nil
	}
	if !info.IsDir() {
		if _, err := searchFile(name); err != nil {
			return nil, false, err
		}
		return hits, truncated, nil
	}
	err = fs.WalkDir(root.FS(), name, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", ".sessions", ".transfers":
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
		cont, _ := searchFile(p)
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

func displayPath(p string) string {
	p = filepath.ToSlash(p)
	if p == "." || p == "" {
		return "/"
	}
	return "/" + strings.TrimPrefix(p, "/")
}
