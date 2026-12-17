package httpapi

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestReEnablingAccessDoesNotReviveOldSignedLink(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	if err := os.WriteFile(filepath.Join(env.cfg.SandboxWorkspace, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	exp, sig, err := env.mgr.SignTransfer("down", "secret.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("path", "secret.txt")
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	oldURL := env.srv.URL + "/transfer/download?" + q.Encode()
	if resp, err := env.client.Get(oldURL); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initial link status = %d", resp.StatusCode)
		}
	}
	if resp := env.do(t, "PATCH", "/api/settings", map[string]any{"access_enabled": false}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status = %d", resp.StatusCode)
	}
	if resp := env.do(t, "PATCH", "/api/settings", map[string]any{"access_enabled": true}, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	resp, err := env.client.Get(oldURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("old link after re-enable status = %d, want 403", resp.StatusCode)
	}
}
