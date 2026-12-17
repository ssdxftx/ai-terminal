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
	maxArchiveEntries    = 100000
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
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
	name, err := normalizeRel(rel)
	if err != nil {
		return "", false, err
	}
	if err := m.ensureResolvedMountBoundary(name); err != nil {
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
	m.lifecycle.RLock()
	defer m.lifecycle.RUnlock()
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
	mounts, err := mountPointsFresh()
	if err != nil {
		return "", fmt.Errorf("read mount table: %w", err)
	}
	canonicalRoot := canonicalMountPath(wsRoot.Name())
	if rel != "." {
		target := resolvedMountBoundaryTarget(canonicalRoot, filepath.FromSlash(rel))
		if mountWithinCanonical(mounts, canonicalRoot, target) {
			return "", ErrCrossDevice
		}
	}
	var total int64
	entriesScanned := 0
	// The walk skips the root entry, but the archive must still contain the
	// selected directory itself. Otherwise an empty directory produces an
	// archive with no entries at all.
	if rootInfo, statErr := wsRoot.Lstat(rel); statErr != nil {
		return "", statErr
	} else if rootInfo.Mode()&fs.ModeSymlink != 0 {
		return "", ErrNotExist
	} else if rootInfo.IsDir() || rootInfo.Mode().IsRegular() {
		rootName := base
		if rootInfo.IsDir() {
			rootName += "/"
		}
		headerBytes := int64(len(rootName)) + maxArchiveBaseBytes
		if len(rootName) > 100 {
			headerBytes += int64(len(rootName)) + 1024
		}
		total += headerBytes
		if !rootInfo.IsDir() {
			total += rootInfo.Size()
		}
		if total > maxArchiveBytes {
			return "", errors.New("directory exceeds archive size limit")
		}
		entries = append(entries, archiveEntry{
			path: rel, name: rootName, isDir: rootInfo.IsDir(),
			size: rootInfo.Size(), mode: rootInfo.Mode().Perm(), modTime: rootInfo.ModTime(),
		})
	}
	err = walkRoot(ctx, wsRoot, rel, func(p string, d fs.DirEntry) error {
		entriesScanned++
		if entriesScanned > maxArchiveEntries {
			return errors.New("directory contains too many entries")
		}
		if isMountPoint(mounts, filepath.Join(canonicalRoot, filepath.FromSlash(p))) {
			if d.IsDir() {
				return filepath.SkipDir
			}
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
			if os.IsNotExist(err) {
				return nil
			}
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
		}
		// Count tar headers as well as file bodies. Long names also produce
		// PAX extended headers, so reserve an extra name-sized block.
		headerBytes := int64(len(archiveName)) + maxArchiveBaseBytes
		if len(archiveName) > 100 {
			headerBytes += int64(len(archiveName)) + 1024
		}
		total += headerBytes
		if !info.IsDir() {
			total += info.Size()
		}
		if total > maxArchiveBytes {
			return errors.New("directory exceeds archive size limit")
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
	keepLimit := maxArchiveCount - m.archiveActive - 1
	if keepLimit < 1 {
		keepLimit = 1
	}
	disk, count, err := m.cleanupArchives(rtRoot, keepLimit)
	if err != nil {
		m.archiveMu.Unlock()
		return "", fmt.Errorf("scan existing archives: %w", err)
	}
	if count+m.archiveActive >= maxArchiveCount {
		m.archiveMu.Unlock()
		return "", errors.New("too many archives; older archives could not be removed")
	}
	if disk+m.archiveReserved+total > maxArchiveTotalBytes {
		m.archiveMu.Unlock()
		return "", errors.New("archive storage limit exceeded")
	}
	m.archiveReserved += total
	reserved := total
	m.archiveActive++
	m.archiveMu.Unlock()
	defer func() {
		m.archiveMu.Lock()
		m.archiveReserved -= reserved
		if m.archiveActive > 0 {
			m.archiveActive--
		}
		m.archiveMu.Unlock()
	}()

	outName := path.Join("transfers", ".at-archive-"+randomSuffix()+".tmp")
	finalName := path.Join("transfers", name)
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
			f, _, openErr = openRegularFileNoSymlinks(wsRoot, filepath.FromSlash(e.path), os.O_RDONLY)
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
	// The reservation was based on uncompressed sizes and header estimates.
	// Correct it with the actual compressed file size before publishing it.
	if st, statErr := rtRoot.Stat(outName); statErr == nil {
		actual := st.Size()
		m.archiveMu.Lock()
		diskNow, _, scanErr := m.cleanupArchives(rtRoot, maxArchiveCount)
		if scanErr != nil {
			m.archiveMu.Unlock()
			_ = rtRoot.Remove(outName)
			return "", fmt.Errorf("scan existing archives: %w", scanErr)
		}
		delta := actual - reserved
		if diskNow+m.archiveReserved+delta > maxArchiveTotalBytes {
			m.archiveMu.Unlock()
			_ = rtRoot.Remove(outName)
			return "", errors.New("archive storage limit exceeded")
		}
		m.archiveReserved += delta
		m.archiveMu.Unlock()
		reserved = actual
	}
	if err := rtRoot.Rename(outName, finalName); err != nil {
		_ = rtRoot.Remove(outName)
		return "", err
	}
	// The published archive is now counted by cleanupArchives. Drop its
	// reservation so the next create does not count it twice.
	if reserved > 0 {
		m.archiveMu.Lock()
		m.archiveReserved -= reserved
		m.archiveMu.Unlock()
		reserved = 0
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

func (m *Manager) cleanupArchives(root *os.Root, retain int) (int64, int, error) {
	if retain <= 0 || retain > maxArchiveCount {
		retain = maxArchiveCount
	}
	dir, err := root.Open("transfers")
	if err != nil {
		return 0, maxArchiveCount, err
	}
	type archiveEntry struct {
		name    string
		modTime time.Time
		size    int64
	}
	var entries []archiveEntry
	scanned := 0
	for {
		batch, readErr := dir.ReadDir(256)
		for _, e := range batch {
			scanned++
			if scanned > maxRuntimeScanEntries {
				_ = dir.Close()
				return 0, maxArchiveCount, fmt.Errorf("archive scan exceeds %d entries", maxRuntimeScanEntries)
			}
			name := e.Name()
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() {
				continue
			}
			cutoff := time.Now().Add(-24 * time.Hour)
			if strings.HasPrefix(name, ".at-archive-") && strings.HasSuffix(name, ".tmp") {
				// Archive crashes and OOM kills can leave temporary files.
				// They are never downloadable and can consume disk forever.
				if info.ModTime().Before(cutoff) {
					_ = root.Remove(path.Join("transfers", name))
				}
				continue
			}
			if !strings.HasSuffix(name, ".tar.gz") {
				continue
			}
			entries = append(entries, archiveEntry{name: name, modTime: info.ModTime(), size: info.Size()})
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			_ = dir.Close()
			return 0, maxArchiveCount, readErr
		}
		if len(batch) == 0 {
			break
		}
	}
	_ = dir.Close()

	cutoff := time.Now().Add(-24 * time.Hour)
	keep := make([]archiveEntry, 0, len(entries))
	for _, e := range entries {
		if e.modTime.Before(cutoff) {
			if err := root.Remove(path.Join("transfers", e.name)); err == nil {
				continue
			}
		}
		// A failed removal still occupies disk and must stay in the budget.
		keep = append(keep, e)
	}
	sort.Slice(keep, func(i, j int) bool { return keep[i].modTime.Before(keep[j].modTime) })
	for len(keep) > retain {
		compacted := false
		for i := 0; i < len(keep) && len(keep) > retain; {
			if err := root.Remove(path.Join("transfers", keep[i].name)); err == nil {
				keep = append(keep[:i], keep[i+1:]...)
				compacted = true
				continue
			}
			i++
		}
		if !compacted {
			break
		}
	}
	total := int64(0)
	for _, a := range keep {
		total += a.size
	}
	for total > maxArchiveTotalBytes && len(keep) > 0 {
		compacted := false
		for i := 0; i < len(keep) && total > maxArchiveTotalBytes; {
			if err := root.Remove(path.Join("transfers", keep[i].name)); err == nil {
				total -= keep[i].size
				keep = append(keep[:i], keep[i+1:]...)
				compacted = true
				continue
			}
			i++
		}
		if !compacted {
			break
		}
	}
	return total, len(keep), nil
}
