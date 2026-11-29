package config

import (
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
)

// TrustedProxies is an immutable set of peer CIDRs whose forwarding headers
// may be believed. X-Forwarded-For is only read when the TCP peer is one of
// these proxies; a request from any other peer is keyed by its socket address,
// so a client cannot spoof its own source IP.
type TrustedProxies struct {
	prefixes []netip.Prefix
}

// ParseTrustedProxies parses the server.trusted_proxies list. Each entry is a
// CIDR; a bare IP is accepted as a single-host prefix (/32 or /128).
func ParseTrustedProxies(entries []string) (TrustedProxies, error) {
	var out TrustedProxies
	for i, entry := range entries {
		raw := strings.TrimSpace(entry)
		if raw == "" {
			return TrustedProxies{}, fmt.Errorf("server.trusted_proxies[%d] must not be empty", i)
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			addr, addrErr := netip.ParseAddr(raw)
			if addrErr != nil {
				return TrustedProxies{}, fmt.Errorf("server.trusted_proxies[%d] is not a valid CIDR: %q", i, entry)
			}
			addr = addr.Unmap()
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		}
		out.prefixes = append(out.prefixes, prefix.Masked())
	}
	return out, nil
}

// Empty reports whether no proxy is trusted.
func (t TrustedProxies) Empty() bool { return len(t.prefixes) == 0 }

func (t TrustedProxies) contains(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	for _, p := range t.prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// Resolve returns the client IP for a request. The socket peer is used unless
// it is trusted and sent an X-Forwarded-For chain, in which case the chain is
// walked right-to-left and the right-most hop that is not a trusted proxy is
// returned. Anything unparseable stops the walk and falls back to the socket
// peer: a header the chain cannot be trusted for must not create a new bucket.
func (t TrustedProxies) Resolve(remoteAddr, forwardedFor string) string {
	peer := parsePeerIP(remoteAddr)
	if !peer.IsValid() || !t.contains(peer) || strings.TrimSpace(forwardedFor) == "" {
		if peer.IsValid() {
			return peer.String()
		}
		return remoteAddr
	}
	hops := strings.Split(forwardedFor, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}
		ip, err := netip.ParseAddr(hop)
		if err != nil {
			return peer.String()
		}
		if !t.contains(ip) {
			return ip.Unmap().String()
		}
	}
	// Every hop was a trusted proxy; the left-most hop is the furthest client
	// we can identify without trusting a proxy to have written anything else.
	for _, hop := range hops {
		hop = strings.TrimSpace(hop)
		if hop == "" {
			continue
		}
		if ip, err := netip.ParseAddr(hop); err == nil {
			return ip.Unmap().String()
		}
	}
	return peer.String()
}

func parsePeerIP(remoteAddr string) netip.Addr {
	remoteAddr = strings.TrimSpace(remoteAddr)
	if addrPort, err := netip.ParseAddrPort(remoteAddr); err == nil {
		return addrPort.Addr().Unmap()
	}
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		remoteAddr = host
	}
	addr, err := netip.ParseAddr(remoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap()
}

// TrustedProxySet is the reloadable form of TrustedProxies. The zero value
// trusts nothing. Set may be called concurrently with Resolve.
type TrustedProxySet struct {
	value atomic.Value // TrustedProxies
}

// Set replaces the trusted proxy list. The caller normally validated it at
// config load; parsing again here keeps direct callers safe.
func (s *TrustedProxySet) Set(entries []string) error {
	parsed, err := ParseTrustedProxies(entries)
	if err != nil {
		return err
	}
	s.value.Store(parsed)
	return nil
}

// Resolve behaves like TrustedProxies.Resolve on the current list.
func (s *TrustedProxySet) Resolve(remoteAddr, forwardedFor string) string {
	parsed, _ := s.value.Load().(TrustedProxies)
	return parsed.Resolve(remoteAddr, forwardedFor)
}
