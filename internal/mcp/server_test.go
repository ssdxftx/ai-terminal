package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/perm"
)

func TestAbsoluteURLIgnoresRequestHost(t *testing.T) {
	s := &Server{}
	got := s.absoluteURL(context.Background(), mcp.CallToolRequest{}, "/transfer/download?x=1")
	if got != "/transfer/download?x=1" {
		t.Fatalf("url = %q", got)
	}
}

func TestAbsoluteURLUsesConfiguredPublicBase(t *testing.T) {
	s := &Server{publicBaseURL: "https://mcp.example.com"}
	got := s.absoluteURL(context.Background(), mcp.CallToolRequest{}, "/transfer/download?x=1")
	if got != "https://mcp.example.com/transfer/download?x=1" {
		t.Fatalf("url = %q", got)
	}
}

func TestAuditSummaryRedactsSensitiveFields(t *testing.T) {
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
		"command": "curl -H 'Authorization: Bearer secret'",
		"content": "password=secret",
		"path":    "/workspace/file.txt",
	}}}
	got := auditSummary(req)
	if strings.Contains(got, "secret") {
		t.Fatalf("audit summary leaked a sensitive value: %s", got)
	}
	if !strings.Contains(got, "/workspace/file.txt") {
		t.Fatalf("audit summary dropped a safe field: %s", got)
	}
}

func TestAuditSummaryBoundsNestedArguments(t *testing.T) {
	nested := map[string]any{
		"outer": map[string]any{
			"command": "printf secret",
			"list":    []any{"a", "b", map[string]any{"password": "secret"}},
		},
	}
	for i := 0; i < 100; i++ {
		nested[fmt.Sprintf("k%d", i)] = strings.Repeat("x", 200)
	}
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: nested}}
	got := auditSummary(req)
	if strings.Contains(got, "secret") {
		t.Fatalf("nested audit summary leaked a secret: %s", got)
	}
	if len(got) > 504 {
		t.Fatalf("audit summary length = %d", len(got))
	}
}

func TestFSAndExecLimits(t *testing.T) {
	s := &Server{}
	for i := 0; i < maxConcurrentFSPerUser; i++ {
		if !s.acquireFSTool(1) {
			t.Fatalf("fs acquire %d failed", i)
		}
	}
	if s.acquireFSTool(1) {
		t.Fatal("per-user fs limit was not enforced")
	}
	for i := 0; i < maxConcurrentFSTools-maxConcurrentFSPerUser; i++ {
		if !s.acquireFSTool(2) {
			t.Fatalf("global fs acquire %d failed", i)
		}
	}
	if s.acquireFSTool(3) {
		t.Fatal("global fs limit was not enforced")
	}
	s.releaseFSTool(1)
	if !s.acquireFSTool(3) {
		t.Fatal("released fs slot was not reusable")
	}

	for i := 0; i < maxConcurrentExecPerUser; i++ {
		if !s.acquireUserExec(1) {
			t.Fatalf("exec acquire %d failed", i)
		}
	}
	if s.acquireUserExec(1) {
		t.Fatal("per-user exec limit was not enforced")
	}
	if !s.acquireUserExec(2) {
		t.Fatal("other users were blocked")
	}
	s.releaseUserExec(1)
	if !s.acquireUserExec(1) {
		t.Fatal("released exec slot was not reusable")
	}
}

func TestAuditSummaryRedactsNestedCredentials(t *testing.T) {
	req := mcp.CallToolRequest{Params: mcp.CallToolParams{Arguments: map[string]any{
		"env":     map[string]any{"API_KEY": "super-secret"},
		"headers": map[string]any{"Authorization": "Bearer super-secret"},
		"path":    "/workspace/ok.txt",
	}}}
	got := auditSummary(req)
	if strings.Contains(got, "super-secret") {
		t.Fatalf("audit summary leaked a nested credential: %s", got)
	}
	if !strings.Contains(got, "/workspace/ok.txt") {
		t.Fatalf("audit summary dropped a safe field: %s", got)
	}
}

func TestRateLimitIsSharedAcrossUserKeys(t *testing.T) {
	s := &Server{}
	for i := 0; i < maxToolCallsPerMinute; i++ {
		if !s.allowToolCall(int64(i+1), 7) {
			t.Fatalf("call %d rejected before the limit", i)
		}
	}
	if s.allowToolCall(9999, 7) {
		t.Fatal("a new key for the same user bypassed the user rate limit")
	}
}

func TestContainerResetRequiresPermissionBit(t *testing.T) {
	s := &Server{}
	key := &db.MCPKey{ID: 1, UserID: 1, Permissions: 0, Enabled: true}
	ctx := WithKey(context.Background(), key)
	res, err := s.handleContainerReset(ctx, mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || !res.IsError {
		t.Fatalf("missing permission bit was not rejected: %+v", res)
	}
}

func TestCancelUserAndKeyCalls(t *testing.T) {
	s := &Server{}
	ctxUser, cancelUser := context.WithCancel(context.Background())
	tokenUser := s.registerToolCancel(1, 2, cancelUser)
	s.CancelUserCalls(2)
	select {
	case <-ctxUser.Done():
	default:
		t.Fatal("user tool call was not canceled")
	}
	s.unregisterToolCancel(1, 2, tokenUser)

	ctxKey, cancelKey := context.WithCancel(context.Background())
	tokenKey := s.registerToolCancel(3, 4, cancelKey)
	s.CancelKeyCalls(3)
	select {
	case <-ctxKey.Done():
	default:
		t.Fatal("key tool call was not canceled")
	}
	s.unregisterToolCancel(3, 4, tokenKey)
}

func TestToolCallRejectsDisabledKeySnapshot(t *testing.T) {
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
	key, err := store.CreateKey(user.ID, "k", "prefix", "hash", perm.MaskFromKeys([]string{"fs_read"}))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	wrapped := s.wrap("fs_read", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	ctx := WithKey(context.Background(), key)
	res, err := wrapped(ctx, mcp.CallToolRequest{})
	if err != nil || res.IsError {
		t.Fatalf("first call failed: %v %+v", err, res)
	}
	disabled := false
	if err := store.UpdateKeyAtomic(key.ID, nil, nil, &disabled); err != nil {
		t.Fatal(err)
	}
	res, err = wrapped(ctx, mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("disabled key snapshot was accepted: %+v", res)
	}
}

func TestShutdownRejectsNewRequestsAndCancelsCalls(t *testing.T) {
	s := &Server{}
	canceled := false
	s.registerToolCancel(1, 2, func() { canceled = true })
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if !canceled {
		t.Fatal("shutdown did not cancel active tool calls")
	}
	rr := httptest.NewRecorder()
	called := false
	s.shutdownGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if called || rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("request after shutdown called=%v status=%d", called, rr.Code)
	}
}

func TestRevocationAfterKeyReadCancelsCallBeforeHandler(t *testing.T) {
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
	key, err := store.CreateKey(user.ID, "k", "prefix", "hash", perm.MaskFromKeys([]string{"fs_read"}))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	handlerCalled := false
	wrapped := s.wrap("fs_read", func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		handlerCalled = true
		return mcp.NewToolResultText("ok"), nil
	})
	s.testAfterKeyRead = func() {
		disabled := false
		if err := store.UpdateKeyAtomic(key.ID, nil, nil, &disabled); err != nil {
			t.Errorf("disable key: %v", err)
		}
		s.CancelKeyCalls(key.ID)
	}
	res, err := wrapped(WithKey(context.Background(), key), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || handlerCalled {
		t.Fatalf("revoked call reached handler: result=%+v called=%v", res, handlerCalled)
	}
}

func TestShutdownAfterKeyReadCancelsCallBeforeHandler(t *testing.T) {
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
	key, err := store.CreateKey(user.ID, "k", "prefix", "hash", perm.MaskFromKeys([]string{"fs_read"}))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store}
	handlerCalled := false
	wrapped := s.wrap("fs_read", func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		handlerCalled = true
		return mcp.NewToolResultText("ok"), nil
	})
	shutdownDone := make(chan error, 1)
	s.testAfterKeyRead = func() {
		go func() { shutdownDone <- s.Shutdown(context.Background()) }()
		deadline := time.Now().Add(2 * time.Second)
		for !s.shuttingDown.Load() && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}
	res, err := wrapped(WithKey(context.Background(), key), mcp.CallToolRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || handlerCalled {
		t.Fatalf("call survived shutdown: result=%+v called=%v", res, handlerCalled)
	}
	if err := <-shutdownDone; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestBeginToolCallRejectsAfterShutdown(t *testing.T) {
	s := &Server{}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, cancel := context.WithCancel(context.Background())
	if _, ok := s.beginToolCall(1, 2, cancel); ok {
		t.Fatal("tool call was accepted after shutdown")
	}
	cancel()
}
