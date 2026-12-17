package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (e *testEnv) rawMCP(t *testing.T, method, path, secret, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("do %s %s: %v", method, path, err)
	}
	return resp
}

func TestStatelessJSONRPC(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`
	resp := env.rawMCP(t, "POST", "/mcp/rpc", secret, initBody)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	var initOut map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&initOut); err != nil {
		t.Fatalf("decode initialize: %v", err)
	}
	result, _ := initOut["result"].(map[string]any)
	if got, _ := result["protocolVersion"].(string); got != "2024-11-05" {
		t.Fatalf("negotiated protocolVersion = %q", got)
	}

	resp = env.rawMCP(t, "POST", "/mcp/rpc", secret, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/list status = %d", resp.StatusCode)
	}
	var listOut map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&listOut); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	result, _ = listOut["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	names := map[string]bool{}
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if name, ok := tool["name"].(string); ok {
			names[name] = true
		}
	}
	if !names["fs_read"] || names["exec"] {
		t.Fatalf("permission filter failed: %v", names)
	}

	resp = env.rawMCP(t, "POST", "/mcp/rpc", secret, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d", resp.StatusCode)
	}

	// Batch requests are accepted by legacy clients.
	resp = env.rawMCP(t, "POST", "/mcp/rpc", secret,
		`[{"jsonrpc":"2.0","id":3,"method":"ping"},{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}]`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("batch status = %d", resp.StatusCode)
	}
	var batch []map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&batch); err != nil {
		t.Fatalf("decode batch: %v", err)
	}
	if len(batch) != 2 {
		t.Fatalf("batch length = %d", len(batch))
	}

	// A POST without a session falls back to the stateless handler on /mcp.
	resp = env.rawMCP(t, "POST", "/mcp", secret, `{"jsonrpc":"2.0","id":5,"method":"tools/list","params":{}}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stateless fallback status = %d", resp.StatusCode)
	}
	var fallback map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&fallback); err != nil {
		t.Fatalf("decode fallback: %v", err)
	}
	if _, ok := fallback["result"].(map[string]any); !ok {
		t.Fatalf("fallback missing result: %v", fallback)
	}
}

func TestLegacySSETransport(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	secret := env.createKey(t, []string{"fs_read"})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", env.srv.URL+"/sse", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Accept", "text/event-stream")
	stream, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("open sse: %v", err)
	}
	defer stream.Body.Close()
	if ct := stream.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}

	reader := bufio.NewReader(stream.Body)
	endpoint := readSSEData(t, reader, "sessionId=")
	u, err := url.Parse(endpoint)
	if err != nil {
		t.Fatalf("parse endpoint %q: %v", endpoint, err)
	}
	sessionID := u.Query().Get("sessionId")
	if sessionID == "" {
		t.Fatalf("missing sessionId in %q", endpoint)
	}

	initBody := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"legacy","version":"1"}}}`
	resp := env.rawMCP(t, "POST", "/messages?session_id="+url.QueryEscape(sessionID), secret, initBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("initialize status = %d", resp.StatusCode)
	}
	initData := readSSEData(t, reader, `"serverInfo"`)
	var initMsg map[string]any
	if err := json.Unmarshal([]byte(initData), &initMsg); err != nil {
		t.Fatalf("decode sse initialize: %v", err)
	}
	result, _ := initMsg["result"].(map[string]any)
	if got, _ := result["protocolVersion"].(string); got != "2024-11-05" {
		t.Fatalf("sse protocolVersion = %q", got)
	}

	resp = env.rawMCP(t, "POST", "/message?sessionId="+url.QueryEscape(sessionID), secret, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("tools/list status = %d", resp.StatusCode)
	}
	listData := readSSEData(t, reader, `"tools"`)
	if !strings.Contains(listData, "fs_read") {
		t.Fatalf("missing fs_read in %s", listData)
	}
}

func TestLegacyMessageRejectsConflictingSessionIDs(t *testing.T) {
	env := newTestEnv(t)
	env.do(t, "POST", "/api/register", map[string]string{"username": "admin", "password": "password123"}, nil)
	keyA := env.createKey(t, []string{"fs_read"})
	keyB := env.createKey(t, []string{"fs_read"})

	victim, closeA := openLegacySession(t, env, keyA)
	defer closeA()
	attacker, closeB := openLegacySession(t, env, keyB)
	defer closeB()

	req, err := http.NewRequest("POST", env.srv.URL+"/message?sessionId="+url.QueryEscape(victim), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+keyB)
	req.Header.Set("Mcp-Session-Id", attacker)
	req.Header.Set("Content-Type", "application/json")
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func openLegacySession(t *testing.T, env *testEnv, secret string) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	req, _ := http.NewRequestWithContext(ctx, "GET", env.srv.URL+"/sse", nil)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Accept", "text/event-stream")
	stream, err := env.client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open sse: %v", err)
	}
	reader := bufio.NewReader(stream.Body)
	endpoint := readSSEData(t, reader, "sessionId=")
	u, err := url.Parse(endpoint)
	if err != nil {
		stream.Body.Close()
		cancel()
		t.Fatalf("parse endpoint %q: %v", endpoint, err)
	}
	sessionID := u.Query().Get("sessionId")
	if sessionID == "" {
		stream.Body.Close()
		cancel()
		t.Fatalf("missing sessionId in %q", endpoint)
	}
	return sessionID, func() {
		stream.Body.Close()
		cancel()
	}
}

func TestLegacySSERequiresAuth(t *testing.T) {
	env := newTestEnv(t)
	resp, err := env.client.Get(env.srv.URL + "/sse")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func readSSEData(t *testing.T, r *bufio.Reader, marker string) string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		line, err := r.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				t.Fatal("sse stream closed")
			}
			t.Fatalf("read sse: %v", err)
		}
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if strings.Contains(data, marker) {
			return data
		}
	}
	t.Fatalf("timed out waiting for %q", marker)
	return ""
}
