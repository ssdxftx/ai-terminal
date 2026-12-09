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
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	maxArchiveBytes      = 512 << 20
	maxArchiveFiles      = 20000
	maxArchiveCount      = 32
	maxArchiveTotalBytes = 2 << 30
	maxArchiveBaseBytes  = 160
	// ArchivePrefix marks a download URL that resolves to a generated archive
	// instead of a workspace path.
	ArchivePrefix = "@archive/"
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
	info, err := root.Lstat(name)
	root.Close()
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, ErrNotExist
		}
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", false, ErrNotRegular
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return "", false, ErrNotRegular
		}
		return rel, false, nil
	}
	archive, err := m.archiveDir(ctx, name)
	if err != nil {
		return "", false, err
	}
	return ArchivePrefix + archive, true, nil
}

// OpenTransfer opens an archive created by PrepareDownload.
func (m *Manager) OpenTransfer(name string) (*os.File, os.FileInfo, error) {
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." || !strings.HasSuffix(name, ".tar.gz") {
		return nil, nil, ErrNotExist
	}
	root, err := m.openRuntimeRoot()
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	f, fi, err := openRegularFile(root, path.Join("transfers", name), os.O_RDONLY)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, ErrNotExist
		}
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
	if len(name) > maxArchiveBaseBytes {
		name = truncateUTF8(name, maxArchiveBaseBytes)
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
	base := safeBaseName(path.Base(filepath.ToSlash(rel)))
	name := fmt.Sprintf("%s-%d-%s.tar.gz", base, time.Now().UnixNano(), randomSuffix())

	type archiveEntry struct {
		path    string
		name    string
		isDir   bool
		size    int64
		mode    os.FileMode
		modTime time.Time
	}
	entries := make([]archiveEntry, 0, 64)
	var total int64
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
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		if len(entries) >= maxArchiveFiles {
			return errors.New("directory contains too many files")
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return nil
		}
		child, err := filepath.Rel(filepath.FromSlash(rel), filepath.FromSlash(p))
		if err != nil {
			return err
		}
		archiveName := path.Join(base, filepath.ToSlash(child))
		if info.IsDir() {
			archiveName += "/"
		} else {
			total += info.Size()
			if total > maxArchiveBytes {
				return errors.New("directory exceeds archive size limit")
			}
		}
		entries = append(entries, archiveEntry{
			path: p, name: archiveName, isDir: info.IsDir(),
			size: info.Size(), mode: info.Mode().Perm(), modTime: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return "", err
	}

	// Reserve the uncompressed size against the global archive budget before
	// writing. cleanupArchives bounds archives already on disk; archiveReserved
	// accounts for concurrent archives that have not been created yet.
	m.archiveMu.Lock()
	disk := m.cleanupArchives(rtRoot)
	if disk+m.archiveReserved+total > maxArchiveTotalBytes {
		m.archiveMu.Unlock()
		return "", errors.New("archive storage limit exceeded")
	}
	m.archiveReserved += total
	m.archiveMu.Unlock()
	defer func() {
		m.archiveMu.Lock()
		m.archiveReserved -= total
		m.archiveMu.Unlock()
	}()

	outName := path.Join("transfers", name)
	out, err := rtRoot.OpenFile(outName, os.O_CREATE|os.O_WRONLY|os.O_EXCL|syscall.O_NOFOLLOW, 0o644)
	if err != nil {
		return "", err
	}
	defer out.Close()
	gz := gzip.NewWriter(out)
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = rtRoot.Remove(outName)
			return "", err
		}
		var f *os.File
		if !e.isDir {
			// Open and validate the file before writing its header. If it was
			// replaced by a FIFO or device after the walk, abort instead of
			// leaving a header without its data in the tar stream.
			var openErr error
			f, _, openErr = openRegularFile(wsRoot, filepath.FromSlash(e.path), os.O_RDONLY)
			if openErr != nil {
				err = openErr
				break
			}
		}
		hdr := &tar.Header{
			Name:    e.name,
			Mode:    int64(e.mode),
			ModTime: e.modTime,
		}
		if e.isDir {
			hdr.Typeflag = tar.TypeDir
		} else {
			hdr.Typeflag = tar.TypeReg
			hdr.Size = e.size
		}
		if werr := tw.WriteHeader(hdr); werr != nil {
			if f != nil {
				_ = f.Close()
			}
			err = werr
			break
		}
		if e.isDir {
			continue
		}
		_, copyErr := io.CopyN(tw, ctxReader{ctx: ctx, r: f}, hdr.Size)
		closeErr := f.Close()
		if copyErr != nil {
			err = copyErr
			break
		}
		if closeErr != nil {
			err = closeErr
			break
		}
	}
	if err != nil {
		_ = tw.Close()
		_ = gz.Close()
		_ = rtRoot.Remove(outName)
		return "", err
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = out.Close()
		_ = rtRoot.Remove(outName)
		return "", err
	}
	if err := gz.Close(); err != nil {
		_ = out.Close()
		_ = rtRoot.Remove(outName)
		return "", err
	}
	if err := out.Close(); err != nil {
		_ = rtRoot.Remove(outName)
		return "", err
	}
	return name, nil
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func randomSuffix() string {
	token, err := randomToken(4)
	if err != nil {
		return "0000"
	}
	return token
}

func (m *Manager) cleanupArchives(root *os.Root) int64 {
	dir, err := root.Open("transfers")
	if err != nil {
		return 0
	}
	type archiveEntry struct {
		name    string
		modTime time.Time
		size    int64
	}
	var entries []archiveEntry
	for {
		batch, readErr := dir.ReadDir(256)
		for _, e := range batch {
			if !strings.HasSuffix(e.Name(), ".tar.gz") {
				continue
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			entries = append(entries, archiveEntry{name: e.Name(), modTime: info.ModTime(), size: info.Size()})
		}
		if readErr != nil {
			break
		}
		if len(batch) == 0 {
			break
		}
	}
	_ = dir.Close()

	cutoff := time.Now().Add(-24 * time.Hour)
	keep := entries[:0]
	for _, e := range entries {
		if e.modTime.Before(cutoff) {
			_ = root.Remove(path.Join("transfers", e.name))
			continue
		}
		keep = append(keep, e)
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].modTime.Before(keep[j].modTime) })
	for len(keep) > maxArchiveCount {
		_ = root.Remove(path.Join("transfers", keep[0].name))
		keep = keep[1:]
	}
	total := int64(0)
	for _, a := range keep {
		total += a.size
	}
	for total > maxArchiveTotalBytes && len(keep) > 0 {
		total -= keep[0].size
		_ = root.Remove(path.Join("transfers", keep[0].name))
		keep = keep[1:]
	}
	return total
}
