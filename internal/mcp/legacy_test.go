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
