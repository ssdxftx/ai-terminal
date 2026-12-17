package iputil

import (
	"fmt"
	"net"
	"net/http"
	"strings"
)

// TrustedProxies decides which immediate peers may supply forwarding headers.
// Forwarding headers from any other peer are ignored so clients cannot spoof
// their address when the service is exposed directly.
type TrustedProxies struct {
	nets []*net.IPNet
}

// NewTrustedProxies parses a list of IP addresses and CIDR ranges.
func NewTrustedProxies(specs []string) (*TrustedProxies, error) {
	tp := &TrustedProxies{}
	for _, spec := range specs {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			continue
		}
		if strings.Contains(spec, "/") {
			_, network, err := net.ParseCIDR(spec)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", spec, err)
			}
			tp.nets = append(tp.nets, network)
			continue
		}
		ip := net.ParseIP(spec)
		if ip == nil {
			return nil, fmt.Errorf("invalid trusted proxy address %q", spec)
		}
		bits := 128
		if v4 := ip.To4(); v4 != nil {
			ip = v4
			bits = 32
		}
		tp.nets = append(tp.nets, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
	}
	return tp, nil
}

// LoopbackTrustedProxies trusts only the local loopback interface.
func LoopbackTrustedProxies() *TrustedProxies {
	tp, _ := NewTrustedProxies([]string{"127.0.0.0/8", "::1/128"})
	return tp
}

// Trusts reports whether the immediate peer is a configured proxy.
func (t *TrustedProxies) Trusts(remoteAddr string) bool {
	if t == nil {
		return false
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	return t.TrustsIP(net.ParseIP(strings.Trim(host, "[]")))
}

// TrustsIP reports whether ip belongs to a configured proxy network.
func (t *TrustedProxies) TrustsIP(ip net.IP) bool {
	if t == nil || ip == nil {
		return false
	}
	for _, network := range t.nets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the address to use for rate limiting and audit logs.
// Forwarding headers are only considered when the immediate peer is trusted.
// The chain is walked from right to left so a client cannot prepend a spoofed
// address when the trusted proxy appends the real peer.
func (t *TrustedProxies) ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(host, "[]")
	peer := net.ParseIP(host)
	if !t.TrustsIP(peer) {
		return host
	}
	const (
		maxForwardedEntries = 64
		maxForwardedBytes   = 8192
	)
	var chain []net.IP
	total := 0
	for _, forwarded := range r.Header.Values("X-Forwarded-For") {
		total += len(forwarded)
		if total > maxForwardedBytes {
			// Never use a partially parsed chain: the entries that were
			// dropped may include the address the trusted proxy appended.
			return host
		}
		for _, part := range strings.Split(forwarded, ",") {
			if len(chain) >= maxForwardedEntries {
				// The chain exceeds the bound. Fail closed to the immediate
				// peer instead of trusting an attacker-controlled prefix.
				return host
			}
			if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
				chain = append(chain, ip)
			}
		}
	}
	if len(chain) > 0 {
		rightmost := chain[len(chain)-1]
		if !rightmost.Equal(peer) && t.TrustsIP(rightmost) {
			// The proxy appended a client address that falls inside the
			// trusted CIDR. Walking further left would reach a value the
			// client prepended, so the rightmost forwarded address is the
			// only defensible choice.
			return rightmost.String()
		}
		chain = append(chain, peer)
		for i := len(chain) - 1; i >= 0; i-- {
			if !t.TrustsIP(chain[i]) {
				return chain[i].String()
			}
		}
		return rightmost.String()
	}
	// X-Real-IP is not part of the forwarding chain and cannot be validated.
	// Trusting it when X-Forwarded-For is absent would let a client that talks
	// to a proxy which does not overwrite the header spoof its address.
	return host
}
