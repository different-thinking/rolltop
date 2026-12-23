// File overview: Which address a request counts as coming from.

package web

import (
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientIP returns the address the rate limits count an attempt against.
//
// Without configuration that is the direct peer, and X-Forwarded-For is ignored:
// a client can write that header itself, and believing it would let a guesser
// take a new address for every attempt. Behind a reverse proxy the peer is the
// proxy, though, and every visitor shares one counter - so a stranger's failed
// sign-ins hold off the owner's. ROLLTOP_TRUSTED_PROXIES names the proxies whose
// word counts, and the header is then read from the right: each proxy appends
// the address it saw, so the last entry that is not itself a trusted proxy is
// the nearest address somebody trustworthy observed. Everything left of it is
// whatever the client sent.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	peer = peer.Unmap()
	forwarded := r.Header.Values("X-Forwarded-For")
	if !s.trustedProxy(peer) {
		if len(forwarded) > 0 && len(s.trustedProxies) == 0 && (peer.IsPrivate() || peer.IsLoopback()) {
			s.proxyHint.Do(func() {
				log.Printf("requests arrive through a reverse proxy but ROLLTOP_TRUSTED_PROXIES is not set: every visitor shares one sign-in limit")
			})
		}
		return addressKey(peer)
	}
	hops := strings.Split(strings.Join(forwarded, ","), ",")
	nearest := peer
	for i := len(hops) - 1; i >= 0; i-- {
		hop, ok := parseForwardedAddress(hops[i])
		if !ok {
			break
		}
		nearest = hop
		if !s.trustedProxy(hop) {
			break
		}
	}
	return addressKey(nearest)
}

func (s *Server) trustedProxy(addr netip.Addr) bool {
	for _, prefix := range s.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func parseForwardedAddress(raw string) (netip.Addr, bool) {
	raw = strings.TrimSpace(raw)
	if addrPort, err := netip.ParseAddrPort(raw); err == nil {
		return addrPort.Addr().Unmap(), true
	}
	addr, err := netip.ParseAddr(strings.Trim(raw, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// addressKey folds an IPv6 address to its /64. That is the smallest block a
// provider hands out, so its holder can use a different address in it for every
// attempt.
func addressKey(addr netip.Addr) string {
	if addr.Is6() {
		if prefix, err := addr.WithZone("").Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return addr.String()
}
