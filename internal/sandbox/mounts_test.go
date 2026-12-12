package sandbox

import (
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
