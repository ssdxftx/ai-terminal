package sandbox

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func TestAccessPolicy(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := &Manager{store: store}

	enabled, max, err := m.AccessPolicy()
	if err != nil || !enabled || max != 15*time.Minute {
		t.Fatalf("defaults: enabled=%v max=%v err=%v", enabled, max, err)
	}
	if ttl, _ := m.ClampAccessTTL(time.Hour); ttl != 15*time.Minute {
		t.Fatalf("clamp hour = %v", ttl)
	}
	if ttl, _ := m.ClampAccessTTL(time.Second); ttl != time.Minute {
		t.Fatalf("clamp second = %v", ttl)
	}
	if ttl, _ := m.ClampAccessTTL(0); ttl != 15*time.Minute {
		t.Fatalf("clamp default = %v", ttl)
	}
	if err := m.SetAccessPolicy(false, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := m.ClampAccessTTL(time.Minute); !errors.Is(err, ErrAccessDisabled) {
		t.Fatalf("expected disabled, got %v", err)
	}
	if err := m.SetAccessPolicy(true, 30*time.Second); err == nil {
		t.Fatal("expected validation error for short ttl")
	}
	if err := m.SetAccessPolicy(true, time.Hour); err != nil {
		t.Fatal(err)
	}
	if ttl, _ := m.ClampAccessTTL(2 * time.Hour); ttl != time.Hour {
		t.Fatalf("clamp 2h = %v", ttl)
	}
}

func TestDisableAccessRevokesExistingLinks(t *testing.T) {
	store, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	m := &Manager{store: store}

	exp, sig, err := m.SignTransfer("down", "file.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	token, _, err := m.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetAccessPolicy(false, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.VerifyTransfer("down", "file.txt", exp, sig); !errors.Is(err, ErrAccessDisabled) {
		t.Fatalf("transfer err = %v, want ErrAccessDisabled", err)
	}
	if _, _, err := m.VerifySite(token); !errors.Is(err, ErrAccessDisabled) {
		t.Fatalf("site err = %v, want ErrAccessDisabled", err)
	}
}
