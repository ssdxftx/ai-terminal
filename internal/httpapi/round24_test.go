package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLegacyMessageSubpathRejectsCrossKeyInjection(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	keyA := env.createKey(t, []string{"fs_read"})
	keyB := env.createKey(t, []string{"fs_read"})
	victim, closeVictim := openLegacySession(t, env, keyA)
	defer closeVictim()

	for _, path := range []string{
		"/message/foo?sessionId=" + url.QueryEscape(victim),
		"/messages/foo?sessionId=" + url.QueryEscape(victim),
	} {
		resp := env.rawMCP(t, "POST", path, keyB, `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("POST %s status = %d, want 404", path, resp.StatusCode)
		}
	}
}

func TestLegacySSESubpathIsRejected(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	resp := env.rawMCP(t, "GET", "/sse/foo", secret, "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /sse/foo status = %d, want 404", resp.StatusCode)
	}
}

func TestCSRFCookieUsesSessionTTL(t *testing.T) {
	env := newTestEnv(t)
	resp := env.do(t, "GET", "/api/csrf", nil, nil)
	resp.Body.Close()
	want := int(env.cfg.SessionTTL.Seconds())
	found := false
	for _, cookie := range resp.Cookies() {
		if cookie.Name == csrfCookie {
			found = true
			if cookie.MaxAge != want {
				t.Fatalf("csrf cookie MaxAge = %d, want %d", cookie.MaxAge, want)
			}
		}
	}
	if !found {
		t.Fatal("missing csrf cookie")
	}
}

func TestDeleteUserCleanupCanBeRetriedAfterResidualFailure(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	env.do(t, "POST", "/api/register", map[string]string{"username": "bob", "password": "password123"}, nil)
	bob, err := env.store.GetUserByUsername("bob")
	if err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-retry", bob.ID)
	env.do(t, "POST", "/api/login", map[string]string{"username": "admin", "password": "password123"}, nil)

	var body map[string]any
	resp := env.do(t, "DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, &body)
	if resp.StatusCode != http.StatusInternalServerError || body["deleted"] != true {
		t.Fatalf("first delete status=%d body=%#v", resp.StatusCode, body)
	}
	if _, err := env.store.GetUserByUsername("bob"); err == nil {
		t.Fatal("bob still exists after deletion")
	}
	if owner, err := env.store.GetSessionOwner("ghost-retry"); err != nil || owner != bob.ID {
		t.Fatalf("session owner row should remain for retry cleanup: owner=%d err=%v", owner, err)
	}
	body = nil
	resp = env.do(t, "DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, &body)
	if resp.StatusCode == http.StatusNotFound {
		t.Fatalf("retry returned 404 instead of attempting residual cleanup")
	}
	if body["deleted"] != true {
		t.Fatalf("retry partial body = %#v", body)
	}
	if _, err := env.store.GetSessionOwner("ghost-retry"); err != nil {
		t.Fatal("session owner disappeared before cleanup succeeded")
	}
	if err := env.store.DeleteSessionOwner("ghost-retry"); err != nil {
		t.Fatal(err)
	}
	resp = env.do(t, "DELETE", fmt.Sprintf("/api/users/%d", bob.ID), nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete with no user and no residual status = %d, want 404", resp.StatusCode)
	}
}

func TestShutdownCancelsAccountCleanupContext(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	user, err := env.store.GetUserByUsername("admin")
	if err != nil {
		t.Fatal(err)
	}
	addGhostRuntimeSession(t, env, "ghost-shutdown", user.ID)
	env.api.Shutdown()
	var body map[string]any
	start := time.Now()
	resp := env.do(t, "POST", "/api/logout-all", nil, &body)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("shutdown cleanup took %v", elapsed)
	}
	if resp.StatusCode != http.StatusInternalServerError || body["logged_out"] != true {
		t.Fatalf("logout-all after shutdown status=%d body=%#v", resp.StatusCode, body)
	}
}

func TestCSRFGenerationMiddlewareUsesSessionTTL(t *testing.T) {
	env := newTestEnv(t)
	req, err := http.NewRequest("GET", env.srv.URL+"/api/me", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	want := int(env.cfg.SessionTTL.Seconds())
	for _, cookie := range resp.Cookies() {
		if cookie.Name == csrfCookie {
			if cookie.MaxAge != want {
				t.Fatalf("middleware csrf cookie MaxAge = %d, want %d", cookie.MaxAge, want)
			}
			return
		}
	}
	t.Fatal("middleware did not issue csrf cookie")
}

func TestCSRFErrorBodyIsJSON(t *testing.T) {
	env := newTestEnv(t)
	req, err := http.NewRequest("GET", env.srv.URL+"/api/csrf", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode csrf response: %v", err)
	}
	if token, _ := out["csrf_token"].(string); strings.TrimSpace(token) == "" {
		t.Fatalf("csrf response = %#v", out)
	}
}
