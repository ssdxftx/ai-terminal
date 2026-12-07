package sandbox

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxArchiveBytes = 512 << 20
	maxArchiveFiles = 20000
	archiveDirName  = ".transfers"
	transferPrefix  = "@transfers/"
)

// PrepareDownload returns a downloadable path. Files are returned unchanged;
// directories are packed into a tar.gz archive in the private runtime dir.
func (m *Manager) PrepareDownload(ctx context.Context, rel string) (string, bool, error) {
	name, err := normalizeRel(rel)
	if err != nil {
		return "", false, err
	}
	root, err := m.openWorkspaceRoot()
	if err != nil {
		return "", false, err
	}
	info, err := root.Stat(name)
	root.Close()
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, ErrNotExist
		}
		return "", false, err
	}
	if !info.IsDir() {
		return rel, false, nil
	}
	archive, err := m.archiveDir(ctx, name)
	if err != nil {
		return "", false, err
	}
	return transferPrefix + archive, true, nil
}

// OpenTransfer opens an archive created by PrepareDownload.
func (m *Manager) OpenTransfer(name string) (*os.File, os.FileInfo, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return nil, nil, ErrNotExist
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	info, err := root.Stat(path.Join("transfers", name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, nil, ErrIsDir
	}
	f, err := root.Open(path.Join("transfers", name))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func safeBaseName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|', 0:
			return '_'
		}
		if r < 0x20 {
			return '_'
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "workspace"
	}
	return name
}

func (m *Manager) archiveDir(ctx context.Context, rel string) (string, error) {
	wsRoot, err := m.openWorkspaceRoot()
	if err != nil {
		return "", err
	}
	defer wsRoot.Close()
	if err := m.ensureRuntimeDirs(); err != nil {
		return "", err
	}
	rtRoot, err := m.openRuntimeRoot()
	if err != nil {
		return "", err
	}
	defer rtRoot.Close()
	m.cleanupArchives(rtRoot)

	base := safeBaseName(path.Base(filepath.ToSlash(rel)))
	name := fmt.Sprintf("%s-%d-%s.tar.gz", base, time.Now().UnixNano(), randomSuffix())

	var total int64
	files := 0
	err = fs.WalkDir(wsRoot.FS(), rel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == rel {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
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

	outName := path.Join("transfers", name)
	out, err := rtRoot.OpenFile(outName, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)

	err = fs.WalkDir(wsRoot.FS(), rel, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == rel {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		child, err := filepath.Rel(filepath.FromSlash(rel), filepath.FromSlash(p))
		if err != nil {
			return err
		}
		archiveName := path.Join(base, filepath.ToSlash(child))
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
		f, err := wsRoot.Open(filepath.FromSlash(p))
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
		_ = rtRoot.Remove(outName)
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

func randomSuffix() string {
	token, err := randomToken(4)
	if err != nil {
		return "0000"
	}
	return token
}

func (m *Manager) cleanupArchives(root *os.Root) {
	dir, err := root.Open("transfers")
	if err != nil {
		return
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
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
		_ = root.Remove(path.Join("transfers", e.Name()))
	}
}
