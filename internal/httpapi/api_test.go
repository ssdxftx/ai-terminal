package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
	"github.com/ssdxftx/ai-terminal/internal/iputil"
	"github.com/ssdxftx/ai-terminal/internal/mcp"
	"github.com/ssdxftx/ai-terminal/internal/sandbox"
)

type testEnv struct {
	srv    *httptest.Server
	client *http.Client
	store  *db.Store
	mgr    *sandbox.Manager
	mcpSrv *mcp.Server
	api    *Server
	cfg    *config.Config
	csrf   string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dir := t.TempDir()
	cfg := &config.Config{
		DataDir:                dir,
		DBPath:                 filepath.Join(dir, "test.db"),
		SandboxWorkspace:       filepath.Join(dir, "workspace"),
		SandboxImage:           "test-image",
		SandboxNetwork:         "bridge",
		SandboxMemory:          "256m",
		SandboxCPUs:            1,
		SandboxPidsLimit:       128,
		SessionTTL:             time.Hour,
		AllowRegister:          true,
		AllowInsecureBootstrap: true,
		OutputLimit:            100000,
		MaxOutputBytes:         1 << 20,
	}
	if err := cfg.EnsureDirs(); err != nil {
		t.Fatalf("dirs: %v", err)
	}
	store, err := db.Open(cfg.DBPath)
	if err != nil {
		t.Fatalf("db: %v", err)
	}
	mgr := sandbox.New(cfg, store)
	mcpSrv := mcp.New(mgr, store, "", nil)
	api := New(cfg, store, mgr, mcpSrv)
	srv := httptest.NewServer(api.Handler())
	jar, _ := cookiejar.New(nil)
	env := &testEnv{srv: srv, client: &http.Client{Jar: jar}, store: store, mgr: mgr, mcpSrv: mcpSrv, api: api, cfg: cfg}
	// Load the SPA once so the CSRF cookie is issued, then remember it.
	if resp, err := env.client.Get(srv.URL + "/"); err == nil {
		resp.Body.Close()
	}
	if u, err := url.Parse(srv.URL); err == nil {
		for _, c := range jar.Cookies(u) {
			if c.Name == csrfCookie {
				env.csrf = c.Value
			}
		}
	}
	t.Cleanup(func() {
		srv.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = mcpSrv.Shutdown(shutdownCtx)
		cancel()
		mgr.Close()
		store.Close()
	})
	return env
}

func (e *testEnv) do(t *testing.T, method, path string, body any, out any) *http.Response {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, e.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if isMutating(method) && e.csrf != "" {
		req.Header.Set("X-CSRF-Token", e.csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
	}
	return resp
}

func TestRegisterFirstUserRequiresBootstrapToken(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.BootstrapToken = "setup-secret"
	resp := env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status without token = %d", resp.StatusCode)
	}
	var reg struct {
		User userView `json:"user"`
	}
	resp = env.do(t, "POST", "/api/register", map[string]string{
		"username": "admin", "password": "password123", "bootstrap_token": "setup-secret",
	}, &reg)
	if resp.StatusCode != http.StatusCreated || reg.User.Role != "admin" {
		t.Fatalf("status with token = %d, user = %+v", resp.StatusCode, reg.User)
	}
}

func TestRegisterFirstUserIsAdmin(t *testing.T) {
	env := newTestEnv(t)
	var reg struct {
		User userView `json:"user"`
	}
	resp := env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, &reg)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if reg.User.Role != "admin" {
		t.Fatalf("first user role = %q", reg.User.Role)
	}

	var me struct {
		IsAdmin bool `json:"is_admin"`
	}
	env.do(t, "GET", "/api/me", nil, &me)
	if !me.IsAdmin {
		t.Fatal("expected admin session")
	}

	var reg2 struct {
		User userView `json:"user"`
	}
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, &reg2)
	if reg2.User.Role != "user" {
		t.Fatalf("second user role = %q", reg2.User.Role)
	}
}

func TestLoginRejectsBadPassword(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "wrongpass"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func (e *testEnv) createKey(t *testing.T, perms []string) string {
	t.Helper()
	var out struct {
		Secret string `json:"secret"`
	}
	resp := e.do(t, "POST", "/api/keys", map[string]any{"name": "test", "permissions": perms}, &out)
	if resp.StatusCode != http.StatusCreated || out.Secret == "" {
		t.Fatalf("create key status=%d secret=%q", resp.StatusCode, out.Secret)
	}
	return out.Secret
}

func (e *testEnv) mcpCall(t *testing.T, secret, sessionID string, payload map[string]any) (*http.Response, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("mcp call: %v", err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func (e *testEnv) initMCP(t *testing.T, secret string) string {
	t.Helper()
	resp, _ := e.mcpCall(t, secret, "", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	sid := resp.Header.Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("missing Mcp-Session-Id")
	}
	return sid
}

func TestMCPToolsFilteredByPermissions(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)

	secret := env.createKey(t, []string{"exec", "fs_read"})
	sid := env.initMCP(t, secret)

	_, out := env.mcpCall(t, secret, sid, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/list", "params": map[string]any{},
	})
	result, _ := out["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	names := map[string]bool{}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if name, ok := tool["name"].(string); ok {
			names[name] = true
		}
	}
	for _, want := range []string{"exec", "fs_list", "fs_read"} {
		if !names[want] {
			t.Errorf("missing tool %q in %v", want, names)
		}
	}
	for _, unwanted := range []string{"fs_write", "container_reset", "upload_url"} {
		if names[unwanted] {
			t.Errorf("tool %q should be hidden", unwanted)
		}
	}
}

func TestMCPRejectsBadKey(t *testing.T) {
	env := newTestEnv(t)
	req, _ := http.NewRequest("POST", env.srv.URL+"/mcp", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Authorization", "Bearer atm_invalid")
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestRotateKey(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)

	var created struct {
		Key    keyView `json:"key"`
		Secret string  `json:"secret"`
	}
	resp := env.do(t, "POST", "/api/keys", map[string]any{"name": "k", "permissions": []string{"exec"}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status = %d", resp.StatusCode)
	}

	var rotated struct {
		Key    keyView `json:"key"`
		Secret string  `json:"secret"`
	}
	resp = env.do(t, "POST", fmt.Sprintf("/api/keys/%d/rotate", created.Key.ID), nil, &rotated)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rotate status = %d", resp.StatusCode)
	}
	if rotated.Secret == "" || rotated.Secret == created.Secret {
		t.Fatal("expected a new secret")
	}
	if _, err := env.store.GetKeyByHash(auth.HashToken(created.Secret)); err == nil {
		t.Fatal("old secret should no longer be valid")
	}
	if _, err := env.store.GetKeyByHash(auth.HashToken(rotated.Secret)); err != nil {
		t.Fatalf("new secret should be valid: %v", err)
	}
}

func mcpText(t *testing.T, out map[string]any) string {
	t.Helper()
	result, ok := out["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result: %v", out)
	}
	content, ok := result["content"].([]any)
	if !ok || len(content) == 0 {
		t.Fatalf("missing content: %v", result)
	}
	first, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("bad content item: %v", content[0])
	}
	text, _ := first["text"].(string)
	return text
}

func TestMCPLongContentNotTruncatedByAudit(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)

	secret := env.createKey(t, []string{"fs_read", "fs_write"})
	sid := env.initMCP(t, secret)

	content := strings.Repeat("0123456789", 30) // 300 chars, over audit truncation limit
	_, writeOut := env.mcpCall(t, secret, sid, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{"name": "fs_write", "arguments": map[string]any{"path": "long.txt", "content": content}},
	})
	if strings.Contains(mcpText(t, writeOut), "isError") {
		t.Fatalf("write failed: %v", writeOut)
	}

	_, readOut := env.mcpCall(t, secret, sid, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "fs_read", "arguments": map[string]any{"path": "long.txt"}},
	})
	text := mcpText(t, readOut)
	if !strings.Contains(text, content) {
		t.Fatalf("stored content was modified; got %q", text)
	}
}

func TestSandboxResetRequiresAdmin(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)

	resp := env.do(t, "POST", "/api/sandbox/reset", map[string]any{"wipe": false}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestLoginRateLimited(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)

	for i := 0; i < 5; i++ {
		resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "wrongpass"}, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d", i, resp.StatusCode)
		}
	}
	resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after failures, got %d", resp.StatusCode)
	}
}

func TestCSRFRejectsMissingToken(t *testing.T) {
	env := newTestEnv(t)
	req, _ := http.NewRequest("POST", env.srv.URL+"/api/register", strings.NewReader(`{"username":"x","password":"password123"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestChangePassword(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)

	resp := env.do(t, "POST", "/api/me/password", map[string]string{
		"current_password": "password123",
		"new_password":     "newpassword123",
	}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("change status = %d", resp.StatusCode)
	}
	// The current device stays signed in.
	if resp := env.do(t, "GET", "/api/me", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("me status = %d", resp.StatusCode)
	}
	env.do(t, "POST", "/api/logout", nil, nil)
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old password should fail, got %d", resp.StatusCode)
	}
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "newpassword123"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("new password should work, got %d", resp.StatusCode)
	}
}

func TestLogoutAll(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	if resp := env.do(t, "POST", "/api/logout-all", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("logout-all status = %d", resp.StatusCode)
	}
	if resp := env.do(t, "GET", "/api/me", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me after logout-all = %d", resp.StatusCode)
	}
}

func TestAdminResetPassword(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatalf("bob lookup: %v", err)
	}
	// Log back in as admin.
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login = %d", resp.StatusCode)
	}
	resp := env.do(t, "PATCH", fmt.Sprintf("/api/users/%d", bob.ID), map[string]string{"password": "resetpass123"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset status = %d", resp.StatusCode)
	}
	env.do(t, "POST", "/api/logout", nil, nil)
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "bob", "password": "resetpass123"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob login with reset password = %d", resp.StatusCode)
	}
}

func TestAdminCannotResetOwnPasswordViaUsers(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	admin, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	resp := env.do(t, "PATCH", fmt.Sprintf("/api/users/%d", admin.ID), map[string]string{"password": "newpassword123"}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("self password reset status = %d, want 400", resp.StatusCode)
	}
	if resp := env.do(t, "GET", "/api/me", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("session should remain valid, got %d", resp.StatusCode)
	}
}

func TestAdminDeleteUserRevokesAccount(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatal(err)
	}
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login = %d", resp.StatusCode)
	}
	if resp := env.do(t, "DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status = %d", resp.StatusCode)
	}
	if _, err := env.store.GetUserByUsername("bob"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("bob still exists: %v", err)
	}
	env.do(t, "POST", "/api/logout", nil, nil)
	if resp := env.do(t, "POST", "/api/login", map[string]string{"username": "bob", "password": "password123"}, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("deleted user login = %d", resp.StatusCode)
	}
}

func TestDashboardHidesHostFieldsFromNonAdmin(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	var out map[string]any
	if resp := env.do(t, "GET", "/api/dashboard", nil, &out); resp.StatusCode != http.StatusOK {
		t.Fatalf("dashboard status = %d", resp.StatusCode)
	}
	sandbox, _ := out["sandbox"].(map[string]any)
	if _, ok := sandbox["workspace"]; ok {
		t.Fatal("non-admin dashboard leaked workspace path")
	}
	if _, ok := sandbox["container_id"]; ok {
		t.Fatal("non-admin dashboard leaked container id")
	}
}

func TestRegisterFirstUserRequiresExplicitInsecureBootstrap(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.AllowInsecureBootstrap = false
	resp := env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
}

func TestOriginAllowedAcceptsConfiguredPublicHost(t *testing.T) {
	s := &Server{cfg: &config.Config{PublicBaseURL: "https://panel.example.com", TrustedProxies: iputil.LoopbackTrustedProxies()}}
	r := httptest.NewRequest("POST", "http://127.0.0.1:8080/api/settings", nil)
	r.Host = "127.0.0.1:8080"
	r.RemoteAddr = "127.0.0.1:1234"
	u, _ := url.Parse("https://panel.example.com")
	if !s.originAllowed(r, u) {
		t.Fatal("configured public origin should be accepted after Host rewrite")
	}
	if s.originAllowed(r, mustURL(t, "https://evil.example.com")) {
		t.Fatal("unrelated origin should be rejected")
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
