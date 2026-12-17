package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ssdxftx/ai-terminal/internal/db"
)

func dbJobOwner(userID int64) db.JobOwner {
	return db.JobOwner{UserID: &userID}
}

func TestMCPSessionWriterIgnoresToolOutput(t *testing.T) {
	s := &Server{sessionOwner: make(map[string]mcpSessionOwner)}
	w := &mcpSessionWriter{ResponseWriter: httptest.NewRecorder(), srv: s, keyID: 1, userID: 1}
	if _, err := w.Write([]byte("data: /message?sessionId=good\n")); err != nil {
		t.Fatal(err)
	}
	if !s.sessionOwnedBy("good", 1) {
		t.Fatal("session id from the SSE endpoint event was not bound")
	}
	if _, err := w.Write([]byte("data: /message?sessionId=evil\n")); err != nil {
		t.Fatal(err)
	}
	if s.sessionOwnedBy("evil", 1) {
		t.Fatal("session id from later tool output was bound")
	}
}

func TestPreviewCSPBlocksExternalRequests(t *testing.T) {
	rr := httptest.NewRecorder()
	setPreviewHeaders(rr, "x.html", "text/html; charset=utf-8", true, true)
	csp := rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'none'") || !strings.Contains(csp, "form-action 'none'") {
		t.Fatalf("single-file preview CSP is too permissive: %q", csp)
	}
	if strings.Contains(csp, "allow-popups") || strings.Contains(csp, "allow-modals") {
		t.Fatalf("single-file preview should not allow popups or modals: %q", csp)
	}
	rr = httptest.NewRecorder()
	setPreviewHeaders(rr, "index.html", "text/html; charset=utf-8", true, false)
	csp = rr.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("site preview CSP is missing origin limits: %q", csp)
	}
	if strings.Contains(csp, "allow-popups") || strings.Contains(csp, "allow-modals") {
		t.Fatalf("site preview should not allow popups or modals: %q", csp)
	}
}

func TestUnbindMCPSessionReleasesOwner(t *testing.T) {
	s := &Server{sessionOwner: make(map[string]mcpSessionOwner)}
	if !s.bindMCPSession("mcp-session-test", 1, 1) {
		t.Fatal("bind failed")
	}
	if !s.sessionOwnedBy("mcp-session-test", 1) {
		t.Fatal("session was not owned")
	}
	s.unbindMCPSession("mcp-session-test")
	if s.sessionOwnedBy("mcp-session-test", 1) {
		t.Fatal("closed session still counts as owned")
	}
}

func TestMCPStreamableSessionIDIgnoresQuery(t *testing.T) {
	r := httptest.NewRequest("POST", "/mcp?sessionId=query-only", nil)
	if got, err := mcpSessionID(r); err != nil || got != "" {
		t.Fatalf("streamable query session id = %q, err=%v", got, err)
	}
	r.Header.Set("Mcp-Session-Id", "header-only")
	if got, err := mcpSessionID(r); err != nil || got != "header-only" {
		t.Fatalf("streamable header session id = %q, err=%v", got, err)
	}
}
