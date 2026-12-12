package perm

import (
	"sort"
	"testing"
)

func TestMaskRoundTrip(t *testing.T) {
	mask := MaskFromKeys([]string{"exec", "fs_read", "download"})
	if !Has(mask, Exec) || !Has(mask, FSRead) || !Has(mask, Download) {
		t.Fatal("mask missing expected bits")
	}
	if Has(mask, FSWrite) {
		t.Fatal("mask should not include fs_write")
	}
	keys := KeysFromMask(mask)
	sort.Strings(keys)
	want := []string{"download", "exec", "fs_read"}
	sort.Strings(want)
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
	}
}

func TestKeysFromZeroMaskIsEmptySlice(t *testing.T) {
	keys := KeysFromMask(0)
	if keys == nil {
		t.Fatal("KeysFromMask(0) returned nil; JSON would encode null")
	}
	if len(keys) != 0 {
		t.Fatalf("KeysFromMask(0) = %v, want empty", keys)
	}
}

func TestMaskFromKeysIgnoresUnknown(t *testing.T) {
	mask := MaskFromKeys([]string{"exec", "nope", "  fs_write "})
	if mask != Exec|FSWrite {
		t.Fatalf("mask = %d", mask)
	}
}

func TestBitForTool(t *testing.T) {
	cases := map[string]int64{
		"exec":         Exec,
		"job_status":   ExecBackground,
		"fs_list":      FSRead,
		"fs_move":      FSDelete,
		"fs_delete":    FSDelete,
		"upload_url":   Upload,
		"download_url": Download,
	}
	for tool, want := range cases {
		got, ok := BitForTool(tool)
		if !ok || got != want {
			t.Errorf("BitForTool(%q) = %d,%v want %d", tool, got, ok, want)
		}
	}
	if _, ok := BitForTool("unknown"); ok {
		t.Error("unknown tool should not map")
	}
}
