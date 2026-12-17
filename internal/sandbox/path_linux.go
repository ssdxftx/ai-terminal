//go:build linux

package sandbox

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const beneathResolve = uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV)

func beneathName(name string) string {
	name = filepath.ToSlash(name)
	if name == "" {
		return "."
	}
	return name
}

func mapBeneathError(err error) error {
	if errors.Is(err, unix.EXDEV) {
		return ErrCrossDevice
	}
	return err
}

// openBeneath opens name relative to rootPath and rejects both root escapes
// and nested mount crossings. The kernel resolves the path against the root
// file descriptor, so a concurrent symlink replacement cannot redirect it.
func openBeneath(rootPath, name string, flags int, perm os.FileMode) (*os.File, error) {
	rootFD, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(rootFD)
	how := unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Mode:    uint64(perm.Perm()),
		Resolve: beneathResolve,
	}
	fd, err := unix.Openat2(rootFD, beneathName(name), &how)
	if err != nil {
		return nil, mapBeneathError(err)
	}
	return os.NewFile(uintptr(fd), filepath.Join(rootPath, filepath.FromSlash(beneathName(name)))), nil
}

func openBeneathNoSymlinks(rootPath, name string, flags int, perm os.FileMode) (*os.File, error) {
	var rootFD int
	var err error
	if strings.HasPrefix(rootPath, "/proc/self/fd/") {
		rootFD, err = unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	} else {
		rootFD, err = unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}
	if err != nil {
		return nil, err
	}
	defer unix.Close(rootFD)
	how := unix.OpenHow{
		Flags:   uint64(flags | unix.O_CLOEXEC),
		Mode:    uint64(perm.Perm()),
		Resolve: beneathResolve | unix.RESOLVE_NO_SYMLINKS,
	}
	fd, err := unix.Openat2(rootFD, beneathName(name), &how)
	if err != nil {
		return nil, mapBeneathError(err)
	}
	return os.NewFile(uintptr(fd), filepath.Join(rootPath, filepath.FromSlash(beneathName(name)))), nil
}

func openDirBeneath(rootPath, name string) (*os.File, error) {
	return openBeneath(rootPath, name, unix.O_RDONLY|unix.O_DIRECTORY, 0)
}

// openDirBeneathNoSymlinks also rejects symlinks in every path component. The
// runtime tree is writable by sandbox users, so following a link there could
// redirect control files into another session or job directory.
func openDirBeneathNoSymlinks(rootPath, name string) (*os.File, error) {
	rootFD, err := unix.Open(rootPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(rootFD)
	how := unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: beneathResolve | unix.RESOLVE_NO_SYMLINKS,
	}
	fd, err := unix.Openat2(rootFD, beneathName(name), &how)
	if err != nil {
		return nil, mapBeneathError(err)
	}
	return os.NewFile(uintptr(fd), filepath.Join(rootPath, filepath.FromSlash(beneathName(name)))), nil
}

func mkdirAllBeneathNoSymlinks(rootPath, dir string, perm os.FileMode) error {
	if dir == "" || dir == "." {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		if part == "" || part == "." {
			continue
		}
		parent := cur
		if parent == "" {
			parent = "."
		}
		parentFile, err := openDirBeneathNoSymlinks(rootPath, parent)
		if err != nil {
			return err
		}
		created := false
		if err := unix.Mkdirat(int(parentFile.Fd()), part, uint32(perm.Perm())); err != nil {
			if !errors.Is(err, unix.EEXIST) {
				parentFile.Close()
				return mapBeneathError(err)
			}
		} else {
			created = true
		}
		parentFile.Close()
		cur = filepath.Join(cur, part)
		child, err := openDirBeneathNoSymlinks(rootPath, cur)
		if err != nil {
			return err
		}
		if created {
			if err := child.Chmod(perm); err != nil {
				child.Close()
				return err
			}
		}
		child.Close()
	}
	return nil
}

func mkdirAllBeneath(rootPath, dir string, perm os.FileMode) error {
	if dir == "" || dir == "." {
		return nil
	}
	cur := ""
	for _, part := range strings.Split(filepath.ToSlash(dir), "/") {
		if part == "" || part == "." {
			continue
		}
		parent := cur
		if parent == "" {
			parent = "."
		}
		parentFile, err := openDirBeneath(rootPath, parent)
		if err != nil {
			return err
		}
		created := false
		if err := unix.Mkdirat(int(parentFile.Fd()), part, uint32(perm.Perm())); err != nil {
			if !errors.Is(err, unix.EEXIST) {
				parentFile.Close()
				return mapBeneathError(err)
			}
		} else {
			created = true
		}
		parentFile.Close()
		cur = filepath.Join(cur, part)
		child, err := openDirBeneath(rootPath, cur)
		if err != nil {
			return err
		}
		if created {
			if err := child.Chmod(perm); err != nil {
				child.Close()
				return err
			}
		}
		child.Close()
	}
	return nil
}

func renameBeneath(rootPath, oldName, newName string) error {
	oldParent, err := openDirBeneath(rootPath, filepath.Dir(oldName))
	if err != nil {
		return err
	}
	defer oldParent.Close()
	newParent, err := openDirBeneath(rootPath, filepath.Dir(newName))
	if err != nil {
		return err
	}
	defer newParent.Close()
	if err := unix.Renameat(int(oldParent.Fd()), filepath.Base(oldName), int(newParent.Fd()), filepath.Base(newName)); err != nil {
		return mapBeneathError(err)
	}
	return nil
}

func renameBeneathNoReplace(rootPath, oldName, newName string) error {
	oldParent, err := openDirBeneath(rootPath, filepath.Dir(oldName))
	if err != nil {
		return err
	}
	defer oldParent.Close()
	newParent, err := openDirBeneath(rootPath, filepath.Dir(newName))
	if err != nil {
		return err
	}
	defer newParent.Close()
	if err := unix.Renameat2(int(oldParent.Fd()), filepath.Base(oldName), int(newParent.Fd()), filepath.Base(newName), unix.RENAME_NOREPLACE); err != nil {
		return mapBeneathError(err)
	}
	return nil
}

func removeAllBeneath(ctx context.Context, rootPath, name string) error {
	if name == "" || name == "." {
		return errors.New("refusing to delete the workspace root")
	}
	parent, err := openDirBeneath(rootPath, filepath.Dir(name))
	if err != nil {
		return err
	}
	defer parent.Close()
	return removeAllAt(ctx, parent, filepath.Base(name))
}

func removeAllAt(ctx context.Context, parent *os.File, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(int(parent.Fd()), name, 0)
	}
	fd, err := unix.Openat2(int(parent.Fd()), name, &unix.OpenHow{
		Flags:   uint64(unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC),
		Resolve: beneathResolve,
	})
	if err != nil {
		return mapBeneathError(err)
	}
	dir := os.NewFile(uintptr(fd), name)
	defer dir.Close()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(256)
		for _, entry := range entries {
			if err := removeAllAt(ctx, dir, entry.Name()); err != nil {
				return err
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return readErr
		}
		if len(entries) == 0 {
			break
		}
	}
	return unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

func createFileAt(dir *os.File, name string, flags int, perm os.FileMode) (*os.File, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, flags|unix.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func renameAt(dir *os.File, oldName, newName string) error {
	return unix.Renameat(int(dir.Fd()), oldName, int(dir.Fd()), newName)
}

func linkAt(dir *os.File, oldName, newName string) error {
	return unix.Linkat(int(dir.Fd()), oldName, int(dir.Fd()), newName, 0)
}

func unlinkAt(dir *os.File, name string) error {
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}

func unixFileMode(mode os.FileMode) uint32 {
	value := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		value |= unix.S_ISUID
	}
	if mode&os.ModeSetgid != 0 {
		value |= unix.S_ISGID
	}
	if mode&os.ModeSticky != 0 {
		value |= unix.S_ISVTX
	}
	return value
}

func chmodAt(dir *os.File, name string, mode os.FileMode) error {
	return unix.Fchmodat(int(dir.Fd()), name, unixFileMode(mode), unix.AT_SYMLINK_NOFOLLOW)
}

func chownAt(dir *os.File, name string, uid, gid int) error {
	return unix.Fchownat(int(dir.Fd()), name, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
}
