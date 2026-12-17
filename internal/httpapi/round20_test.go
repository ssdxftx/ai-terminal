package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/mcp"
)

func TestMCPInitializePreflightRejectsAtQuota(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	key, err := env.store.GetKeyByHash(auth.HashToken(secret))
	if err != nil {
		t.Fatal(err)
	}
	env.api.sessionMu.Lock()
	env.api.sessionOwner = make(map[string]mcpSessionOwner)
	for i := 0; i < maxMCPBoundSessionsUser; i++ {
		env.api.sessionOwner[fmt.Sprintf("full-%d", i)] = mcpSessionOwner{keyID: key.ID, userID: user.ID, at: time.Now()}
	}
	env.api.sessionMu.Unlock()
	resp, _ := env.mcpCall(t, secret, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("initialize status = %d, want 503", resp.StatusCode)
	}
	if resp.Header.Get("Mcp-Session-Id") != "" {
		t.Fatal("rejected initialize returned a session id")
	}
	env.api.sessionMu.Lock()
	count := len(env.api.sessionOwner)
	env.api.sessionMu.Unlock()
	if count != maxMCPBoundSessionsUser {
		t.Fatalf("owner entries = %d, want %d", count, maxMCPBoundSessionsUser)
	}
}

func TestMCPModernProtocolIgnoresStaleSessionHeader(t *testing.T) {
	s := &Server{sessionOwner: make(map[string]mcpSessionOwner)}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	key := &db.MCPKey{ID: 1, UserID: 1}
	makeReq := func(modern bool) *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Header.Set("Mcp-Session-Id", "stale-session")
		if modern {
			req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		}
		return req.WithContext(mcp.WithKey(req.Context(), key))
	}
	rr := httptest.NewRecorder()
	s.mcpSessionGuard(next).ServeHTTP(rr, makeReq(true))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("modern request with stale session header status = %d", rr.Code)
	}
	rr = httptest.NewRecorder()
	s.mcpSessionGuard(next).ServeHTTP(rr, makeReq(false))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("legacy request with unknown session header status = %d, want 404", rr.Code)
	}
}

func TestMCPSessionWriterBindingFailureCancelsLegacyStream(t *testing.T) {
	s := &Server{sessionOwner: make(map[string]mcpSessionOwner)}
	for i := 0; i < maxMCPBoundSessionsUser; i++ {
		s.sessionOwner[fmt.Sprintf("full-%d", i)] = mcpSessionOwner{keyID: 1, userID: 1, at: time.Now()}
	}
	canceled := false
	rec := httptest.NewRecorder()
	w := &mcpSessionWriter{
		ResponseWriter: rec,
		srv:            s,
		keyID:          1,
		userID:         1,
		cancel:         func() { canceled = true },
	}
	_, err := w.Write([]byte("event: endpoint\ndata: /message?sessionId=blocked\r\n\r\n"))
	if err == nil {
		t.Fatal("expected binding failure to abort the SSE write")
	}
	if !canceled {
		t.Fatal("legacy SSE stream was not canceled after binding failure")
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
	if s.sessionOwnedBy("blocked", 1) {
		t.Fatal("rejected legacy session was bound")
	}
}

func TestCloseUserStreamsCancelsByUser(t *testing.T) {
	s := &Server{}
	canceled := false
	token := s.registerStreamCancel(10, 20, func() { canceled = true })
	s.closeUserStreams(20)
	if !canceled {
		t.Fatal("user stream was not canceled")
	}
	s.unregisterStreamCancel(10, 20, token)
	if len(s.streamUserCancels) != 0 {
		t.Fatal("user stream cancel was not unregistered")
	}
}

func TestCreateKeyBlockedDuringUserLifecycle(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	release := env.mgr.BeginUserLifecycle(user.ID)
	defer release()
	resp := env.do(t, "POST", "/api/keys", map[string]any{"name": "blocked", "permissions": []string{"fs_read"}}, nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("status during lifecycle change = %d, want 409", resp.StatusCode)
	}
	release()
	resp = env.do(t, "POST", "/api/keys", map[string]any{"name": "allowed", "permissions": []string{"fs_read"}}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status after lifecycle change = %d, want 201", resp.StatusCode)
	}
}

func TestUpdateKeyPermissionsCancelsActiveStreams(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	var created struct {
		Key keyView `json:"key"`
	}
	resp := env.do(t, "POST", "/api/keys", map[string]any{"name": "k", "permissions": []string{"fs_read", "exec"}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	canceled := false
	token := env.api.registerStreamCancel(created.Key.ID, created.Key.UserID, func() { canceled = true })
	defer env.api.unregisterStreamCancel(created.Key.ID, created.Key.UserID, token)
	resp = env.do(t, "PATCH", fmt.Sprintf("/api/keys/%d", created.Key.ID), map[string]any{"permissions": []string{"fs_read"}}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d", resp.StatusCode)
	}
	if !canceled {
		t.Fatal("permission reduction did not cancel the active key stream")
	}
}

func TestChangePasswordCancelsUserStreams(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Key keyView `json:"key"`
	}
	resp := env.do(t, "POST", "/api/keys", map[string]any{"name": "k", "permissions": []string{"fs_read"}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}
	canceled := false
	token := env.api.registerStreamCancel(created.Key.ID, user.ID, func() { canceled = true })
	defer env.api.unregisterStreamCancel(created.Key.ID, user.ID, token)
	resp = env.do(t, "POST", "/api/me/password", map[string]string{
		"current_password": "password123",
		"new_password":     "newpassword123",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("password change status = %d", resp.StatusCode)
	}
	if !canceled {
		t.Fatal("password change did not cancel the user's active stream")
	}
}
