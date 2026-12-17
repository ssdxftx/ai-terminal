package httpapi

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ssdxftx/ai-terminal/internal/config"
	"github.com/ssdxftx/ai-terminal/internal/db"
)

func (e *testEnv) rawPost(t *testing.T, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.csrf != "" {
		req.Header.Set("X-CSRF-Token", e.csrf)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestDeleteUserRevokesCredentialsBeforeCleanupCompletes(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.CreateSession("bob-session-hash", bob.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.CreateKey(bob.ID, "k", "prefix", "bob-key-hash", 0); err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-delete", bob.ID)
	env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil)
	var body map[string]any
	resp := env.do(t, "DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, &body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("delete status = %d, want 500 partial success", resp.StatusCode)
	}
	if body["deleted"] != true {
		t.Fatalf("partial-success body = %#v", body)
	}
	if _, err := env.store.GetUserByUsername("bob"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("bob still exists: %v", err)
	}
	if _, err := env.store.GetSession("bob-session-hash"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("bob session still exists: %v", err)
	}
	if _, err := env.store.GetKeyByHash("bob-key-hash"); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("bob key still exists: %v", err)
	}
}

func TestLoginLimiterRejectsBeforeJSONDecode(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	for i := 0; i < 5; i++ {
		resp := env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "wrongpass"}, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d", i, resp.StatusCode)
		}
	}
	resp := env.rawPost(t, "/api/login", "{")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("blocked malformed login status = %d, want 429", resp.StatusCode)
	}
}

func TestMalformedLoginCountsAgainstIPBudget(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	for i := 0; i < 5; i++ {
		resp := env.rawPost(t, "/api/login", "{")
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("malformed attempt %d status = %d, want 400", i, resp.StatusCode)
		}
	}
	resp := env.rawPost(t, "/api/login", "{")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("malformed login after budget status = %d, want 429", resp.StatusCode)
	}
}

func TestChangePasswordLimiterRejectsBeforeJSONDecode(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	for i := 0; i < 5; i++ {
		resp := env.do(t, "POST", "/api/me/password", map[string]string{
			"current_password": "wrongpass",
			"new_password":     "newpassword123",
		}, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("attempt %d status = %d", i, resp.StatusCode)
		}
	}
	resp := env.rawPost(t, "/api/me/password", "{")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("blocked malformed password change status = %d, want 429", resp.StatusCode)
	}
}

func TestOriginAllowedRejectsSchemeAndPathViolations(t *testing.T) {
	s := &Server{cfg: &config.Config{}}
	r := httptest.NewRequest("POST", "https://panel.example.com/api/settings", nil)
	r.Host = "panel.example.com"
	r.TLS = &tls.ConnectionState{}
	if s.originAllowed(r, mustURL(t, "http://panel.example.com")) {
		t.Fatal("http origin accepted on direct TLS")
	}
	if s.originAllowed(r, mustURL(t, "https://panel.example.com/path")) {
		t.Fatal("origin with path accepted")
	}
	if s.originAllowed(r, mustURL(t, "https://panel.example.com?x=1")) {
		t.Fatal("origin with query accepted")
	}
	if !s.originAllowed(r, mustURL(t, "https://panel.example.com")) {
		t.Fatal("valid https origin rejected")
	}
}

func TestValidOriginHostRejectsWildcards(t *testing.T) {
	invalid := []string{"*", "*.example.com", "https://example.com", "example.com/path", "example.com:99999", "::1"}
	for _, host := range invalid {
		if validOriginHost(host) {
			t.Fatalf("invalid origin host accepted: %q", host)
		}
	}
	valid := []string{"localhost", "panel.example.com", "127.0.0.1:8080", "[::1]", "[::1]:8080"}
	for _, host := range valid {
		if !validOriginHost(host) {
			t.Fatalf("valid origin host rejected: %q", host)
		}
	}
}

func TestPreviewSiteRedirectEscapesDecodedPath(t *testing.T) {
	env := newTestEnv(t)
	site := filepath.Join(env.cfg.SandboxWorkspace, "site")
	dir := filepath.Join(site, "a?b#")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	token, _, err := env.mgr.SignSite("site", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	client := *env.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequest("GET", env.srv.URL+"/preview-site/"+url.PathEscape(token)+"/a%3Fb%23", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", resp.StatusCode)
	}
	want := "/preview-site/" + token + "/a%3Fb%23/"
	if got := resp.Header.Get("Location"); got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}
