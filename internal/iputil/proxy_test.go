package iputil

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClientIPIgnoresForwardingHeadersFromUntrustedPeer(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"127.0.0.1/32"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "192.168.1.20:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	if got := trusted.ClientIP(r); got != "192.168.1.20" {
		t.Fatalf("client ip = %q", got)
	}
}

func TestClientIPTrustsConfiguredProxy(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.9, 10.1.2.3")
	if got := trusted.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("client ip = %q", got)
	}
}

func TestClientIPIgnoresPrependedSpoof(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9")
	if got := trusted.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("client ip = %q", got)
	}
}

func TestNewTrustedProxiesRejectsInvalid(t *testing.T) {
	if _, err := NewTrustedProxies([]string{"not-an-ip"}); err == nil {
		t.Fatal("expected invalid proxy to be rejected")
	}
	if _, err := NewTrustedProxies([]string{"10.0.0.0/33"}); err == nil {
		t.Fatal("expected invalid CIDR to be rejected")
	}
}

func TestClientIPUsesAllForwardedForHeaders(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Add("X-Forwarded-For", "1.2.3.4")
	r.Header.Add("X-Forwarded-For", "203.0.113.9")
	if got := trusted.ClientIP(r); got != "203.0.113.9" {
		t.Fatalf("client ip = %q", got)
	}
}

func TestClientIPAllTrustedChainUsesRightmostForwarded(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 10.5.0.9")
	if got := trusted.ClientIP(r); got != "10.5.0.9" {
		t.Fatalf("client ip = %q", got)
	}
}

func TestClientIPRejectsOversizedForwardedChain(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	for i := 0; i < 100; i++ {
		r.Header.Add("X-Forwarded-For", "203.0.113.9")
	}
	if got := trusted.ClientIP(r); got != "10.1.2.3" {
		t.Fatalf("oversized chain must fall back to the peer, got %q", got)
	}
}

func TestClientIPRejectsTruncatedChainWithAppendedClient(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	for i := 0; i < 64; i++ {
		r.Header.Add("X-Forwarded-For", "203.0.113.9")
	}
	r.Header.Add("X-Forwarded-For", "198.51.100.7")
	if got := trusted.ClientIP(r); got != "10.1.2.3" {
		t.Fatalf("truncated chain must fall back to the peer, got %q", got)
	}
}

func TestClientIPRejectsOversizedForwardedHeader(t *testing.T) {
	trusted, err := NewTrustedProxies([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Set("X-Forwarded-For", strings.Repeat("203.0.113.9,", 700)+"198.51.100.7")
	if got := trusted.ClientIP(r); got != "10.1.2.3" {
		t.Fatalf("oversized header must fall back to the peer, got %q", got)
	}
}
