package mcp

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLegacyLargeRequestIsNotTruncatedByProbe(t *testing.T) {
	s := New(nil, nil, "", nil)
	pad := strings.Repeat("x", legacyProbeBytes+4096)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{"_meta":{"pad":%q}}}`, pad)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code == http.StatusRequestEntityTooLarge {
		t.Fatalf("large legacy request was rejected: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Code != http.StatusOK && rec.Code != http.StatusAccepted && rec.Code != http.StatusBadRequest {
		t.Fatalf("unexpected status %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDropStreamableSessionUnregistersState(t *testing.T) {
	s := New(nil, nil, "", nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rec := httptest.NewRecorder()
	s.StreamableHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("initialize status = %d: %s", rec.Code, rec.Body.String())
	}
	sid := rec.Header().Get("Mcp-Session-Id")
	if sid == "" {
		t.Fatal("missing Mcp-Session-Id")
	}
	if got := s.sessionStates.Load(); got != 1 {
		t.Fatalf("registered sessions = %d, want 1", got)
	}
	s.DropStreamableSession(sid)
	if got := s.sessionStates.Load(); got != 0 {
		t.Fatalf("registered sessions after drop = %d, want 0", got)
	}
}
