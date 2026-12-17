package mcp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
)

func TestWrapRejectsRotatedKeySnapshot(t *testing.T) {
	dir := t.TempDir()
	store, err := db.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	user, _, err := store.CreateFirstUser("admin", "hash")
	if err != nil {
		t.Fatal(err)
	}
	key, err := store.CreateKey(user.ID, "k", "oldprefix", "oldhash", perm.MaskFromKeys([]string{"fs_read"}))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	handlerCalled := false
	wrapped := s.wrap("fs_read", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		handlerCalled = true
		return mcp.NewToolResultText("ok"), nil
	})
	if err := store.UpdateKeySecret(key.ID, "newprefix", "newhash"); err != nil {
		t.Fatalf("rotate key: %v", err)
	}
	res, err := wrapped(WithKey(context.Background(), key), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || handlerCalled {
		t.Fatalf("stale rotated key reached handler: result=%+v called=%v", res, handlerCalled)
	}
}

func TestToolTimeoutTinyPositiveIsNotHour(t *testing.T) {
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"timeout_seconds": 1e-12}
	got := toolTimeout(req)
	if got <= 0 || got > 1e9 {
		t.Fatalf("tiny positive timeout = %v, want small positive duration", got)
	}
}
