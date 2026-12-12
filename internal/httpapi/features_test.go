package httpapi

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mcpRPC(t *testing.T, env *testEnv, secret, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest("POST", env.srv.URL+"/mcp/rpc", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func toolText(t *testing.T, raw string) string {
	t.Helper()
	var out struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode tool result: %v (%s)", err, raw)
	}
	if len(out.Result.Content) == 0 {
		t.Fatalf("missing content: %s", raw)
	}
	return out.Result.Content[0].Text
}

func TestTransferPreview(t *testing.T) {
	env := newTestEnv(t)
	path := filepath.Join(env.cfg.SandboxWorkspace, "preview.html")
	if err := os.WriteFile(path, []byte("<h1>hello preview</h1>"), 0o644); err != nil {
		t.Fatal(err)
	}
	exp, sig, err := env.mgr.SignTransfer("view", "preview.html", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	link := env.srv.URL + "/transfer/preview?path=preview.html&exp=" + itoa(exp) + "&sig=" + sig
	resp, err := env.client.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("content-type = %q", ct)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Fatalf("csp = %q", csp)
	}
	if !strings.Contains(string(body), "hello preview") {
		t.Fatalf("body = %s", body)
	}

	bad, err := env.client.Get(env.srv.URL + "/transfer/preview?path=preview.html&exp=" + itoa(exp) + "&sig=deadbeef")
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("bad signature status = %d", bad.StatusCode)
	}
}

func TestDirectoryArchiveDownload(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"download"})

	dir := filepath.Join(env.cfg.SandboxWorkspace, "project", "sub")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"download_url","arguments":{"path":"project"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	text := toolText(t, raw)
	m := regexp.MustCompile(`GET (\S+)`).FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("no url in %q", text)
	}
	resp, err := env.client.Get(resolveTestURL(env, m[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("archive status = %d", resp.StatusCode)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		t.Fatalf("gzip: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar: %v", err)
		}
		data, _ := io.ReadAll(tr)
		found[hdr.Name] = string(data)
	}
	if found["project/sub/a.txt"] != "alpha" || found["project/sub/b.txt"] != "beta" {
		t.Fatalf("archive entries = %v", found)
	}
}

func TestDownloadResponseNoStore(t *testing.T) {
	env := newTestEnv(t)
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
	resp, err := env.client.Get(env.srv.URL + "/transfer/download?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("Cache-Control = %q", cc)
	}
}

func TestDownloadSignatureCannotOpenArchive(t *testing.T) {
	env := newTestEnv(t)
	dir := filepath.Join(env.cfg.SandboxWorkspace, "project")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	downloadPath, archived, err := env.mgr.PrepareDownload(context.Background(), "project")
	if err != nil {
		t.Fatal(err)
	}
	if !archived {
		t.Fatal("expected a directory archive")
	}
	name := strings.TrimPrefix(downloadPath, "@archive/")
	exp, sig, err := env.mgr.SignTransfer("down", "@transfers/"+name, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{}
	q.Set("path", "@transfers/"+name)
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", sig)
	resp, err := env.client.Get(env.srv.URL + "/transfer/download?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

func TestFSSearch(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})
	src := filepath.Join(env.cfg.SandboxWorkspace, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\n// hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "note.txt"), []byte("hello text\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fs_search","arguments":{"pattern":"hello","path":"/src","glob":"*.go"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	text := toolText(t, raw)
	if !strings.Contains(text, "/src/main.go:2:") || strings.Contains(text, "note.txt") {
		t.Fatalf("search = %q", text)
	}
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func resolveTestURL(env *testEnv, raw string) string {
	if strings.HasPrefix(raw, "/") {
		return env.srv.URL + raw
	}
	return raw
}

func TestPreviewSite(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"download"})

	site := filepath.Join(env.cfg.SandboxWorkspace, "site")
	if err := os.MkdirAll(filepath.Join(site, "img"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"index.html":   `<link rel="stylesheet" href="style.css"><h1>site ok</h1><script src="app.js"></script>`,
		"style.css":    "h1{color:red}",
		"app.js":       "console.log('ok')",
		"img/logo.svg": `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(site, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"preview_site","arguments":{"path":"site"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	text := toolText(t, raw)
	m := regexp.MustCompile(`GET (\S+)`).FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("no url in %q", text)
	}
	base := resolveTestURL(env, m[1])
	if !strings.HasSuffix(base, "/") {
		t.Fatalf("site url should end with slash: %q", base)
	}

	checks := []struct {
		path  string
		ctype string
		body  string
	}{
		{"", "text/html", "site ok"},
		{"style.css", "text/css", "color:red"},
		{"app.js", "application/javascript", "console.log"},
		{"img/logo.svg", "image/svg+xml", "svg"},
	}
	for _, c := range checks {
		resp, err := env.client.Get(base + c.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d", c.path, resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, c.ctype) {
			t.Fatalf("%s content-type = %q", c.path, ct)
		}
		if !strings.Contains(string(body), c.body) {
			t.Fatalf("%s body = %s", c.path, body)
		}
	}

	resp, err := env.client.Get(base + "missing.txt")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing status = %d", resp.StatusCode)
	}

	bad, err := env.client.Get(env.srv.URL + "/preview-site/bad-token/")
	if err != nil {
		t.Fatal(err)
	}
	bad.Body.Close()
	if bad.StatusCode != http.StatusForbidden {
		t.Fatalf("bad token status = %d", bad.StatusCode)
	}
}

func TestAccessPolicySettings(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"download"})
	if err := os.WriteFile(filepath.Join(env.cfg.SandboxWorkspace, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp := env.do(t, "PATCH", "/api/settings", map[string]any{"access_enabled": false}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status = %d", resp.StatusCode)
	}
	var settings struct {
		Access struct {
			Enabled bool   `json:"enabled"`
			MaxTTL  string `json:"max_ttl"`
		} `json:"access"`
	}
	env.do(t, "GET", "/api/settings", nil, &settings)
	if settings.Access.Enabled {
		t.Fatal("access should be disabled")
	}

	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"preview_url","arguments":{"path":"hello.txt"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	if text := toolText(t, raw); !strings.Contains(text, "disabled") {
		t.Fatalf("expected disabled error, got %q", text)
	}

	resp = env.do(t, "PATCH", "/api/settings", map[string]any{"access_enabled": true, "access_max_ttl": "1m"}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enable status = %d", resp.StatusCode)
	}
	env.do(t, "GET", "/api/settings", nil, &settings)
	if !settings.Access.Enabled || settings.Access.MaxTTL != "1m0s" {
		t.Fatalf("settings = %+v", settings.Access)
	}

	status, raw = mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"preview_url","arguments":{"path":"hello.txt","expires_seconds":86400}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	text := toolText(t, raw)
	m := regexp.MustCompile(`GET (\S+)`).FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("no url in %q", text)
	}
	u, err := url.Parse(m[1])
	if err != nil {
		t.Fatal(err)
	}
	exp, err := strconv.ParseInt(u.Query().Get("exp"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if delta := exp - time.Now().Unix(); delta > 65 {
		t.Fatalf("effective ttl too long: %d seconds", delta)
	}
}

func TestSignedURLsIgnoreRequestHost(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"download"})
	if err := os.WriteFile(filepath.Join(env.cfg.SandboxWorkspace, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"download_url","arguments":{"path":"hello.txt"}}}`
	req, err := http.NewRequest("POST", env.srv.URL+"/mcp/rpc", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "attacker.example"
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	text := toolText(t, string(raw))
	if strings.Contains(text, "attacker.example") {
		t.Fatalf("signed link used request Host: %q", text)
	}
	m := regexp.MustCompile(`GET (\S+)`).FindStringSubmatch(text)
	if len(m) != 2 || !strings.HasPrefix(m[1], "/") {
		t.Fatalf("expected relative link, got %q", text)
	}
}

func TestDisablingAccessRevokesIssuedLink(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"download"})
	if err := os.WriteFile(filepath.Join(env.cfg.SandboxWorkspace, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	status, raw := mcpRPC(t, env, secret, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"preview_url","arguments":{"path":"hello.txt"}}}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	text := toolText(t, raw)
	m := regexp.MustCompile(`GET (\S+)`).FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("no url in %q", text)
	}
	resp := env.do(t, "PATCH", "/api/settings", map[string]any{"access_enabled": false}, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("disable status = %d", resp.StatusCode)
	}
	old, err := env.client.Get(resolveTestURL(env, m[1]))
	if err != nil {
		t.Fatal(err)
	}
	old.Body.Close()
	if old.StatusCode != http.StatusForbidden {
		t.Fatalf("old link status = %d, want 403", old.StatusCode)
	}
}
