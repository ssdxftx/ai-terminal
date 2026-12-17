package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestMountWithinWorkspace(t *testing.T) {
	root := "/data/workspace"
	mounts := map[string]struct{}{
		"/":                         {},
		"/data":                     {},
		root:                        {},
		root + "/shared":            {},
		root + "/shared/deep":       {},
		"/data/workspace-other":     {},
		"/data/workspace-other/sub": {},
	}
	cases := []struct {
		target string
		want   bool
	}{
		{root, false},
		{root + "/plain.txt", false},
		{root + "/shared", true},
		{root + "/shared/file.txt", true},
		{root + "/shared/deep/file.txt", true},
		{"/data/workspace-other/file", false},
	}
	for _, tc := range cases {
		if got := mountWithinWorkspace(mounts, root, tc.target); got != tc.want {
			t.Errorf("mountWithinWorkspace(%q) = %v, want %v", tc.target, got, tc.want)
		}
	}
}

func TestHasMountAtOrBelowRoot(t *testing.T) {
	mounts := map[string]struct{}{"/data": {}}
	if !hasMountAtOrBelow(mounts, "/") {
		t.Fatal("root should contain every mount target")
	}
	if !hasMountAtOrBelow(mounts, "/data") {
		t.Fatal("/data should match itself")
	}
	if hasMountAtOrBelow(mounts, "/data/other") {
		t.Fatal("unrelated path should not match")
	}
}

func TestNestedMountTargets(t *testing.T) {
	data := []byte(`1 0 8:1 / / rw - ext4 /dev/sda1 rw
2 1 8:1 / /workspace rw - ext4 /dev/sda1 rw
3 1 8:2 / /workspace/shared rw - ext4 /dev/sdb1 rw
4 1 8:3 / /workspace/shared/deep rw - ext4 /dev/sdc1 rw
5 1 8:1 / /other rw - ext4 /dev/sda1 rw
`)
	got := nestedMountTargets(data, "/workspace")
	if len(got) != 2 || got[0] != "/workspace/shared" || got[1] != "/workspace/shared/deep" {
		t.Fatalf("nested mounts = %v", got)
	}
}

func TestMountBoundaryTargetResolvesIntermediateSymlink(t *testing.T) {
	dir := t.TempDir()
	canonicalRoot := canonicalMountPath(dir)
	secret := filepath.Join(canonicalRoot, "secret")
	if err := os.Mkdir(secret, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("secret", filepath.Join(canonicalRoot, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	mounts := map[string]struct{}{secret: {}}
	target, err := canonicalEntryPath(canonicalRoot, "link/file.txt")
	if err != nil {
		t.Fatalf("target: %v", err)
	}
	if target != filepath.Join(secret, "file.txt") {
		t.Fatalf("target = %q, want %q", target, filepath.Join(secret, "file.txt"))
	}
	if !mountWithinCanonical(mounts, canonicalRoot, target) {
		t.Fatal("resolved target should be inside the nested mount")
	}
	if _, err := mountBoundaryTarget(mounts, canonicalRoot, "link/file.txt", false); !errors.Is(err, ErrCrossDevice) {
		t.Fatalf("err = %v, want ErrCrossDevice", err)
	}
	if _, err := mountBoundaryTarget(mounts, canonicalRoot, "link/file.txt", true); !errors.Is(err, ErrCrossDevice) {
		t.Fatalf("subtree err = %v, want ErrCrossDevice", err)
	}
	finalLink, err := mountBoundaryTarget(mounts, canonicalRoot, "link", false)
	if err != nil {
		t.Fatalf("final symlink: %v", err)
	}
	if finalLink != filepath.Join(canonicalRoot, "link") {
		t.Fatalf("final symlink target = %q", finalLink)
	}
}

func TestCanonicalMountPathResolvesExistingPrefix(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	got := canonicalMountPath(filepath.Join(link, "missing", "file.txt"))
	want := filepath.Join(real, "missing", "file.txt")
	if got != want {
		t.Fatalf("canonicalMountPath = %q, want %q", got, want)
	}
}

func TestResolvedMountBoundaryCatchesFinalSymlink(t *testing.T) {
	dir := t.TempDir()
	canonicalRoot := canonicalMountPath(dir)
	shared := filepath.Join(canonicalRoot, "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("shared", filepath.Join(canonicalRoot, "link")); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	mounts := map[string]struct{}{shared: {}}
	target := resolvedMountBoundaryTarget(canonicalRoot, "link")
	if target != shared {
		t.Fatalf("target = %q, want %q", target, shared)
	}
	if !mountWithinCanonical(mounts, canonicalRoot, target) {
		t.Fatal("final symlink into nested mount was not detected")
	}
}
