package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/auth"
	"github.com/ssdxftx/ai-terminal/internal/perm"
)

func TestSecurityHeaders(t *testing.T) {
	env := newTestEnv(t)
	resp, err := env.client.Get(env.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("x-frame-options = %q", got)
	}
	if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("x-content-type-options = %q", got)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("csp = %q", csp)
	}
}

func TestSVGPreviewForcesAttachment(t *testing.T) {
	env := newTestEnv(t)
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`
	if err := os.WriteFile(filepath.Join(env.cfg.SandboxWorkspace, "evil.svg"), []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}
	exp, sig, err := env.mgr.SignTransfer("view", "evil.svg", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := env.client.Get(env.srv.URL + "/transfer/preview?path=evil.svg&exp=" + itoa(exp) + "&sig=" + sig)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Fatalf("content-disposition = %q", got)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("csp = %q", csp)
	}

	site := filepath.Join(env.cfg.SandboxWorkspace, "site")
	if err := os.MkdirAll(site, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(site, "evil.svg"), []byte(svg), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _, err := env.mgr.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = env.client.Get(env.srv.URL + "/preview-site/" + token + "/evil.svg")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Fatalf("site content-disposition = %q", got)
	}
}

func TestEmptyPermissionsGrantNothing(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)

	var created struct {
		Key keyView `json:"key"`
	}
	resp := env.do(t, "POST", "/api/keys", map[string]any{"name": "empty", "permissions": []string{}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if created.Key.Permissions != 0 || len(created.Key.PermissionKeys) != 0 {
		t.Fatalf("empty permissions granted %+v", created.Key)
	}
	var listed struct {
		Keys []struct {
			PermissionKeys json.RawMessage `json:"permission_keys"`
		} `json:"keys"`
	}
	resp = env.do(t, "GET", "/api/keys", nil, &listed)
	if resp.StatusCode != http.StatusOK || len(listed.Keys) != 1 {
		t.Fatalf("list keys status=%d keys=%d", resp.StatusCode, len(listed.Keys))
	}
	if string(listed.Keys[0].PermissionKeys) != "[]" {
		t.Fatalf("permission_keys JSON = %s, want []", listed.Keys[0].PermissionKeys)
	}
	resp = env.do(t, "PATCH", fmt.Sprintf("/api/keys/%d", created.Key.ID), map[string]any{}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty key update status = %d, want 400", resp.StatusCode)
	}

	resp = env.do(t, "POST", "/api/keys", map[string]any{"name": "reset", "permissions": []string{"container_reset"}}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("container_reset create status = %d", resp.StatusCode)
	}
}

func TestMCPContainerResetRequiresAdminUser(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatal(err)
	}
	plain, prefix, hash, err := auth.NewAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CreateKey(bob.ID, "reset", prefix, hash, perm.ContainerReset); err != nil {
		t.Fatal(err)
	}
	status, raw := mcpRPC(t, env, plain, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"container_reset","arguments":{"wipe_workspace":true}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if !strings.Contains(raw, "administrator") && !strings.Contains(raw, "not found") {
		t.Fatalf("expected administrator denial, got %q", raw)
	}
}

func TestJobsAreFilteredByOwner(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	admin, _ := env.store.GetUserByUsername("admin")
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, _ := env.store.GetUserByUsername("bob")
	adminID, bobID := admin.ID, bob.ID
	if err := env.store.CreateJob("adminjob", "default", "echo admin", time.Now().Unix(), dbJobOwner(adminID)); err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateJob("bobjob", "default", "echo bob", time.Now().Unix(), dbJobOwner(bobID)); err != nil {
		t.Fatal(err)
	}

	var bobJobs struct {
		Jobs []struct {
			ID string `json:"id"`
		} `json:"jobs"`
	}
	env.do(t, "GET", "/api/jobs", nil, &bobJobs)
	if len(bobJobs.Jobs) != 1 || bobJobs.Jobs[0].ID != "bobjob" {
		t.Fatalf("bob jobs = %+v", bobJobs.Jobs)
	}

	secret := env.createKey(t, []string{"exec_background"})
	env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil)
	var adminJobs struct {
		Jobs []struct {
			ID string `json:"id"`
		} `json:"jobs"`
	}
	env.do(t, "GET", "/api/jobs", nil, &adminJobs)
	if len(adminJobs.Jobs) != 2 {
		t.Fatalf("admin jobs = %+v", adminJobs.Jobs)
	}

	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"job_status","arguments":{"job_id":"adminjob"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if text := toolText(t, raw); !strings.Contains(text, "job not found") {
		t.Fatalf("expected cross-user denial, got %q", text)
	}
}

func TestCannotDemoteLastAdmin(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	admin, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	resp := env.do(t, "PATCH", fmt.Sprintf("/api/users/%d", admin.ID), map[string]string{"role": "user"}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestCSRFEndpointIssuesUsableToken(t *testing.T) {
	env := newTestEnv(t)
	var out struct {
		Token string `json:"csrf_token"`
	}
	resp := env.do(t, "GET", "/api/csrf", nil, &out)
	if resp.StatusCode != http.StatusOK || out.Token == "" {
		t.Fatalf("csrf endpoint status=%d token=%q", resp.StatusCode, out.Token)
	}
	env.csrf = out.Token
	resp = env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register with csrf token status = %d", resp.StatusCode)
	}
}

func TestPermissionsHideContainerResetForNonAdmin(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	var admin struct {
		Permissions []perm.Definition `json:"permissions"`
	}
	env.do(t, "GET", "/api/permissions", nil, &admin)
	found := false
	for _, def := range admin.Permissions {
		if def.Bit == perm.ContainerReset {
			found = true
		}
	}
	if !found {
		t.Fatal("admin permissions do not include container_reset")
	}
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	var user struct {
		Permissions []perm.Definition `json:"permissions"`
	}
	env.do(t, "GET", "/api/permissions", nil, &user)
	for _, def := range user.Permissions {
		if def.Bit == perm.ContainerReset {
			t.Fatal("non-admin permissions include container_reset")
		}
	}
}

func TestDecodeJSONRejectsTrailingValue(t *testing.T) {
	env := newTestEnv(t)
	req, err := http.NewRequest("POST", env.srv.URL+"/api/login", strings.NewReader(`{"username":"a","password":"b"}{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", env.csrf)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestPreviewSiteDirectoryRedirect(t *testing.T) {
	env := newTestEnv(t)
	site := filepath.Join(env.cfg.SandboxWorkspace, "site")
	if err := os.MkdirAll(filepath.Join(site, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(site, "sub", "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _, err := env.mgr.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Jar: env.client.Jar,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(env.srv.URL + "/preview-site/" + token + "/sub")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	if got := resp.Header.Get("Location"); got != "/preview-site/"+token+"/sub/" {
		t.Fatalf("location = %q", got)
	}
}
