package sandbox

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// mountPoints returns the mount targets visible in this mount namespace.
// Comparing st_dev alone cannot distinguish a same-filesystem bind mount from
// an ordinary directory, so recursive workspace operations must also consult
// this set before descending. Callers that must fail closed should use
// mountPointsChecked instead.
func mountPoints() map[string]struct{} {
	mounts, _ := mountPointsChecked()
	return mounts
}

const (
	maxMountInfoBytes = 64 << 20
	mountCacheTTL     = 2 * time.Second
)

var mountCache struct {
	mu     sync.Mutex
	at     time.Time
	mounts map[string]struct{}
}

// mountPointsChecked returns the mount targets or an error when the kernel
// mount table cannot be read. Read paths share a very short cache; destructive
// operations use mountPointsFresh so a newly added mount is never missed.
func mountPointsChecked() (map[string]struct{}, error) {
	return mountPointsCached(false)
}

func mountPointsFresh() (map[string]struct{}, error) {
	return mountPointsCached(true)
}

func mountPointsCached(fresh bool) (map[string]struct{}, error) {
	mountCache.mu.Lock()
	defer mountCache.mu.Unlock()
	if !fresh && mountCache.mounts != nil && time.Since(mountCache.at) < mountCacheTTL {
		return mountCache.mounts, nil
	}
	mounts, err := readMountPoints()
	if err != nil {
		return nil, err
	}
	mountCache.mounts = mounts
	mountCache.at = time.Now()
	return mounts, nil
}

func readMountPoints() (map[string]struct{}, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxMountInfoBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxMountInfoBytes {
		return nil, fmt.Errorf("mountinfo exceeds %d bytes", maxMountInfoBytes)
	}
	out := make(map[string]struct{})
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		target := unescapeMountPath(fields[4])
		if target == "" || !filepath.IsAbs(target) {
			continue
		}
		out[filepath.Clean(target)] = struct{}{}
	}
	if len(out) == 0 {
		return nil, errors.New("mountinfo contains no mount points")
	}
	return out, nil
}

// nestedMountTargets returns mount targets strictly below root from a
// mountinfo stream. It is used to inspect the sandbox container, where the
// control process cannot see the container's nested mounts directly.
func nestedMountTargets(data []byte, root string) []string {
	root = filepath.Clean(root)
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		target := filepath.Clean(unescapeMountPath(fields[4]))
		if target == root || !within(root, target) {
			continue
		}
		out = append(out, target)
	}
	return out
}

func unescapeMountPath(path string) string {
	if !strings.Contains(path, `\`) {
		return path
	}
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		if path[i] == '\\' && i+3 < len(path) {
			if v, err := strconv.ParseUint(path[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(path[i])
	}
	return b.String()
}

func isMountPoint(mounts map[string]struct{}, path string) bool {
	if len(mounts) == 0 {
		return false
	}
	_, ok := mounts[filepath.Clean(path)]
	return ok
}

// hasMountAtOrBelow reports whether path itself or any child is a mount target.
// A recursive delete must refuse the whole subtree before removing siblings of
// a nested mount.
func hasMountAtOrBelow(mounts map[string]struct{}, path string) bool {
	if len(mounts) == 0 {
		return false
	}
	clean := filepath.Clean(path)
	prefix := clean
	if clean != string(filepath.Separator) {
		prefix += string(filepath.Separator)
	}
	for mount := range mounts {
		if mount == clean || strings.HasPrefix(mount, prefix) {
			return true
		}
	}
	return false
}

// mountWithinWorkspace reports whether target is at or below a mount target
// nested inside the workspace. The workspace root itself may be a bind mount
// (Docker mode), so it is explicitly excluded; otherwise every path would be
// considered to cross a boundary.
func mountWithinWorkspace(mounts map[string]struct{}, root, target string) bool {
	return mountWithinCanonical(mounts, canonicalMountPath(root), canonicalMountPath(target))
}

// mountWithinCanonical is mountWithinWorkspace for callers that already
// resolved the workspace root and target. Recursive deletes use it to avoid an
// EvalSymlinks call for every entry.
func mountWithinCanonical(mounts map[string]struct{}, root, target string) bool {
	if len(mounts) == 0 {
		return false
	}
	root = filepath.Clean(root)
	target = filepath.Clean(target)
	for mount := range mounts {
		mount = filepath.Clean(mount)
		if mount == root || !within(root, mount) {
			continue
		}
		if mount == target || within(mount, target) {
			return true
		}
	}
	return false
}

// canonicalMountPath resolves the longest existing prefix of a path so a
// symlinked data directory compares equal to Docker's resolved mount source
// even when the final path does not exist yet.
func canonicalMountPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = filepath.Clean(path)
	}
	clean := filepath.Clean(abs)
	current := clean
	suffix := ""
	for {
		if resolved, err := filepath.EvalSymlinks(current); err == nil {
			if suffix == "" {
				return resolved
			}
			return filepath.Join(resolved, suffix)
		}
		parent := filepath.Dir(current)
		if parent == current {
			return clean
		}
		suffix = filepath.Join(filepath.Base(current), suffix)
		current = parent
	}
}
