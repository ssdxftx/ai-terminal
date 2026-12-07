package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxArchiveBytes = 512 << 20
	maxArchiveFiles = 20000
	archiveDirName  = ".transfers"
)

// PrepareDownload returns a downloadable workspace-relative path. Files are
// returned unchanged; directories are packed into a tar.gz archive under
// /workspace/.transfers and the archive path is returned instead.
func (m *Manager) PrepareDownload(rel string) (string, bool, error) {
	abs, err := m.Resolve(rel)
	if err != nil {
		return "", false, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, ErrNotExist
		}
		return "", false, err
	}
	if !info.IsDir() {
		return rel, false, nil
	}
	name, err := m.archiveDir(abs)
	if err != nil {
		return "", false, err
	}
	return archiveDirName + "/" + name, true, nil
}

func (m *Manager) archiveDir(abs string) (string, error) {
	root, err := filepath.Abs(m.cfg.SandboxWorkspace)
	if err != nil {
		return "", err
	}
	destDir := filepath.Join(root, archiveDirName)
	if err := os.MkdirAll(destDir, 0o777); err != nil {
		return "", err
	}
	m.cleanupArchives(destDir)

	base := filepath.Base(abs)
	base = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		return r
	}, base)
	if base == "" || base == "." {
		base = "workspace"
	}
	name := fmt.Sprintf("%s-%s.tar.gz", base, time.Now().Format("20060102-150405"))

	var total int64
	files := 0
	err = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == abs {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		files++
		if files > maxArchiveFiles {
			return errors.New("directory contains too many files")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() {
			total += info.Size()
			if total > maxArchiveBytes {
				return errors.New("directory exceeds archive size limit")
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	out, err := os.OpenFile(filepath.Join(destDir, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)
	baseName := filepath.Base(abs)

	err = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == abs {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(abs, path)
		if err != nil {
			return err
		}
		archiveName := filepath.ToSlash(filepath.Join(baseName, rel))
		hdr := &tar.Header{
			Name:    archiveName,
			Mode:    int64(info.Mode().Perm()),
			ModTime: info.ModTime(),
		}
		if info.IsDir() {
			hdr.Typeflag = tar.TypeDir
			hdr.Name += "/"
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = info.Size()
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, f)
		closeErr := f.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = os.Remove(filepath.Join(destDir, name))
		return "", err
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	if err := gz.Close(); err != nil {
		return "", err
	}
	return name, nil
}

func (m *Manager) cleanupArchives(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-24 * time.Hour)
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".tar.gz") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}
