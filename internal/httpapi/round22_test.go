package httpapi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/iputil"
)

func addGhostRuntimeSession(t *testing.T, env *testEnv, sessionID string, userID int64) {
	t.Helper()
	runtimeDir := env.cfg.RuntimeDir
	if runtimeDir == "" {
		runtimeDir = filepath.Join(env.cfg.DataDir, "runtime")
	}
	dir := filepath.Join(runtimeDir, "sessions", sessionID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "shell.pid"), []byte("999999 deadbeef"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetSessionOwner(sessionID, userID); err != nil {
		t.Fatal(err)
	}
}

func TestLogoutAllReportsIncompleteRuntimeCleanup(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-session", user.ID)
	var body map[string]any
	resp := env.do(t, "POST", "/api/logout-all", nil, &body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if body["sessions_closed"] != false || body["logged_out"] != true {
		t.Fatalf("unexpected partial-success body: %#v", body)
	}
}

func TestChangePasswordReportsIncompleteRuntimeCleanup(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-session", user.ID)
	var body map[string]any
	resp := env.do(t, "POST", "/api/me/password", map[string]string{
		"current_password": "password123",
		"new_password":     "newpassword123",
	}, &body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if body["sessions_closed"] != false || body["changed"] != true {
		t.Fatalf("unexpected partial-success body: %#v", body)
	}
}

func TestAdminPasswordResetReportsIncompleteRuntimeCleanup(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-session", bob.ID)
	env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil)
	var body map[string]any
	resp := env.do(t, "PATCH", fmt.Sprintf("/api/users/%d", bob.ID), map[string]string{"password": "newpassword123"}, &body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if body["sessions_closed"] != false || body["updated"] != true {
		t.Fatalf("unexpected partial-success body: %#v", body)
	}
}

func TestPreviewSiteCSPUsesConfiguredPublicOrigin(t *testing.T) {
	s := &Server{cfg: &config.Config{PublicBaseURL: "https://public.example.com/prefix"}}
	req := httptest.NewRequest("GET", "http://internal.local/", nil)
	origins := s.previewRequestOriginsForRequest(req)
	if origins != "https://public.example.com" {
		t.Fatalf("origins = %q, want configured public origin", origins)
	}
	rr := httptest.NewRecorder()
	setPreviewHeadersForOrigin(rr, "index.html", "text/html; charset=utf-8", true, false, origins)
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "https://public.example.com") || strings.Contains(csp, "internal.local") {
		t.Fatalf("preview CSP = %q", csp)
	}
}

func TestPreviewSiteCSPUsesTrustedForwardedOrigin(t *testing.T) {
	trusted, err := iputil.NewTrustedProxies([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{TrustedProxies: trusted}}
	req := httptest.NewRequest("GET", "http://internal.local/", nil)
	req.RemoteAddr = "127.0.0.1:4321"
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := s.previewRequestOriginsForRequest(req); got != "https://proxy.example.com" {
		t.Fatalf("origins = %q, want forwarded origin", got)
	}
}
