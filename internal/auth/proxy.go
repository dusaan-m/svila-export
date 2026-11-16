package auth

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

type ProxyConfig struct {
	trusted []netip.Prefix
}

func NewProxyConfig(trusted []netip.Prefix) *ProxyConfig {
	copied := make([]netip.Prefix, len(trusted))
	copy(copied, trusted)
	return &ProxyConfig{trusted: copied}
}

func RemoteIP(r *http.Request) netip.Addr {
	if r == nil || r.RemoteAddr == "" {
		return netip.Addr{}
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// Strip optional IPv6 zone if present before parsing; netip handles zones too, but Unmap cleans ::ffff:.
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

func (p *ProxyConfig) IsTrustedPeer(addr netip.Addr) bool {
	if p == nil || !addr.IsValid() {
		return false
	}
	unmapped := addr.Unmap()
	for _, prefix := range p.trusted {
		if prefix.Contains(unmapped) {
			return true
		}
	}
	return false
}

// ClientIP extracts the real client IP, honoring CF-Connecting-IP and X-Forwarded-For
// only when the immediate peer IP is inside TRUSTED_PROXIES.
func (p *ProxyConfig) ClientIP(r *http.Request) string {
	peer := RemoteIP(r)
	if !peer.IsValid() {
		if r != nil {
			return r.RemoteAddr
		}
		return ""
	}
	if !p.IsTrustedPeer(peer) {
		return peer.String()
	}

	if cfIP := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cfIP != "" {
		if addr, err := netip.ParseAddr(cfIP); err == nil {
			return addr.Unmap().String()
		}
	}

	if xffValues := r.Header.Values("X-Forwarded-For"); len(xffValues) > 0 {
		var hops []netip.Addr
		for _, headerVal := range xffValues {
			for _, part := range strings.Split(headerVal, ",") {
				token := strings.TrimSpace(part)
				if token == "" {
					continue
				}
				if addr, err := netip.ParseAddr(token); err == nil {
					hops = append(hops, addr.Unmap())
				}
			}
		}
		if len(hops) > 0 {
			for i := len(hops) - 1; i >= 0; i-- {
				if !p.IsTrustedPeer(hops[i]) {
					return hops[i].String()
				}
			}
			return hops[0].String()
		}
	}

	return peer.String()
}

// IsHTTPS reports whether the request arrived over TLS directly or via a trusted proxy
// advertising X-Forwarded-Proto: https or Cloudflare CF-Visitor {"scheme":"https"}.
func (p *ProxyConfig) IsHTTPS(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	peer := RemoteIP(r)
	if !p.IsTrustedPeer(peer) {
		return false
	}
	proto := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))
	// Inspect the rightmost entry added by the nearest trusted proxy hop.
	if idx := strings.LastIndex(proto, ","); idx >= 0 {
		proto = strings.TrimSpace(proto[idx+1:])
	}
	if proto != "" {
		return strings.EqualFold(proto, "https")
	}

	if cfVisitor := strings.TrimSpace(r.Header.Get("CF-Visitor")); cfVisitor != "" {
		var parsed struct {
			Scheme string `json:"scheme"`
		}
		if err := json.Unmarshal([]byte(cfVisitor), &parsed); err == nil {
			return strings.EqualFold(strings.TrimSpace(parsed.Scheme), "https")
		}
	}
	return false
}
