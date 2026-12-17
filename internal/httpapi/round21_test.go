package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/config"
)

func TestLegacyMessageRejectsModernHeaderFromOtherKey(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	keyA := env.createKey(t, []string{"fs_read"})
	keyB := env.createKey(t, []string{"fs_read"})

	victim, closeA := openLegacySession(t, env, keyA)
	defer closeA()
	_, closeB := openLegacySession(t, env, keyB)
	defer closeB()

	req, err := http.NewRequest("POST",
		env.srv.URL+"/message?sessionId="+url.QueryEscape(victim),
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyB)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2026-07-28")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("modern header on legacy message status = %d, want 404", resp.StatusCode)
	}
}

func TestLegacySSECloseReleasesSessionOwner(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	key, err := env.store.GetKeyByHash(auth.HashToken(secret))
	if err != nil {
		t.Fatal(err)
	}
	sessionID, closeStream := openLegacySession(t, env, secret)
	if !env.api.sessionOwnedBy(sessionID, key.ID) {
		t.Fatal("legacy SSE session was not bound")
	}
	closeStream()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !env.api.sessionOwnedBy(sessionID, key.ID) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("legacy SSE session owner was not released after disconnect")
}

func TestMCPRequestRateLimitCoversToolsList(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	env.api.mcpRequestLimiter = newLoginLimiter(2, time.Minute, time.Minute)

	for i := 0; i < 2; i++ {
		resp := env.rawMCP(t, "POST", "/mcp/rpc", secret, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d status = %d", i, resp.StatusCode)
		}
	}
	resp := env.rawMCP(t, "POST", "/mcp/rpc", secret, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-budget status = %d, want 429", resp.StatusCode)
	}
}

func TestUnchangedNetworkSettingDoesNotFailWhenDockerUnavailable(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	resp := env.do(t, "PATCH", "/api/settings", map[string]any{
		"allow_register": true,
		"network":        "bridge",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestPreviewSiteRejectsDirectorySymlinkEscape(t *testing.T) {
	env := newTestEnv(t)
	ws := env.cfg.SandboxWorkspace
	if err := os.MkdirAll(filepath.Join(ws, "site"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ws, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ws, "private", "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../private", filepath.Join(ws, "site", "link")); err != nil {
		t.Fatal(err)
	}
	token, _, err := env.mgr.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := env.client.Get(env.srv.URL + "/preview-site/" + token + "/link/secret.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("symlink escape status = %d, want 404", resp.StatusCode)
	}
	resp, err = env.client.Get(env.srv.URL + "/preview-site/" + token + "/link")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("symlink directory redirect status = %d, want 404", resp.StatusCode)
	}
}

func TestPrefixedPublicURLIsAcceptedForLegacyEndpoint(t *testing.T) {
	s := &Server{cfg: &config.Config{PublicBaseURL: "https://example.com/prefix"}}
	line := "data: https://example.com/prefix/message?sessionId=abc123"
	if got := s.sseEndpointSessionID(line); got != "abc123" {
		t.Fatalf("session id = %q, want abc123", got)
	}
	line = "data: https://example.com/other/message?sessionId=abc123"
	if got := s.sseEndpointSessionID(line); got != "" {
		t.Fatalf("unrelated path accepted: %q", got)
	}
}

func TestPreviewSiteCSPIncludesExplicitOrigin(t *testing.T) {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://preview.testpreview/", nil)
	setPreviewHeadersForOrigin(rr, "index.html", "text/html; charset=utf-8", true, false, previewRequestOrigins(req))
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "http://preview.testpreview") ||
		!strings.Contains(csp, "https://preview.testpreview") {
		t.Fatalf("preview CSP lacks explicit origin: %q", csp)
	}
}

func TestHealthPingUsesDetachedContext(t *testing.T) {
	env := newTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil).WithContext(ctx)
	rr := httptest.NewRecorder()
	env.api.handleHealth(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("health with canceled request status = %d, want 200", rr.Code)
	}
}

func TestCloseKeyStreamsReleasesSessionOwnerBindings(t *testing.T) {
	s := &Server{sessionOwner: make(map[string]mcpSessionOwner)}
	if !s.bindMCPSession("key-session", 7, 9) {
		t.Fatal("bind failed")
	}
	s.closeKeyStreams(7)
	if s.sessionOwnedBy("key-session", 7) {
		t.Fatal("session owner remained after key stream close")
	}
}

func TestMCPShutdownClosesLegacySSEAndRejectsMessages(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	sessionID, closeStream := openLegacySession(t, env, secret)
	defer closeStream()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := env.mcpSrv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("mcp shutdown: %v", err)
	}
	resp := env.rawMCP(t, "POST", "/message?sessionId="+url.QueryEscape(sessionID), secret, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	resp.Body.Close()
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK {
		t.Fatalf("message after shutdown was accepted: %d", resp.StatusCode)
	}
	resp = env.rawMCP(t, "POST", "/mcp/rpc", secret, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("rpc after shutdown status = %d, want 503", resp.StatusCode)
	}
}
