package sandbox

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
)

// walkRoot visits entries below start in bounded directory batches. Unlike
// fs.WalkDir on os.Root.FS(), it never materializes an entire directory in
// memory, so an attacker-controlled directory with many entries cannot cause a
// large allocation before the caller's entry limit is checked.
func walkRoot(ctx context.Context, root *os.Root, start string, fn func(p string, d fs.DirEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := openDirFile(root, start)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer dir.Close()
	return walkRootDir(ctx, root, dir, start, fn)
}

func walkRootDir(ctx context.Context, root *os.Root, dir *os.File, rel string, fn func(p string, d fs.DirEntry) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := dir.ReadDir(256)
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := entry.Name()
			if rel != "." && rel != "" {
				p = path.Join(rel, p)
			}
			if err := fn(p, entry); err != nil {
				if errors.Is(err, fs.SkipDir) && entry.IsDir() {
					continue
				}
				return err
			}
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			child, err := openDirFile(root, p)
			if err != nil {
				if os.IsNotExist(err) || errors.Is(err, ErrCrossDevice) {
					continue
				}
				return err
			}
			err = walkRootDir(ctx, root, child, p, fn)
			closeErr := child.Close()
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return readErr
		}
	}
}
