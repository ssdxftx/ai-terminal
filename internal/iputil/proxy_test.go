package iputil

import (
	"net/http/httptest"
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
