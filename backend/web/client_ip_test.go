// File overview: Tests for the address a rate limit counts against.

package web

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tc := range []struct {
		name      string
		trusted   []netip.Prefix
		peer      string
		forwarded []string
		want      string
	}{
		{"no proxy configured ignores the header", nil, "10.0.0.1:1", []string{"203.0.113.9"}, "10.0.0.1"},
		{"a stranger's header is ignored", proxies, "198.51.100.4:1", []string{"203.0.113.9"}, "198.51.100.4"},
		{"the proxy's word counts", proxies, "10.0.0.1:1", []string{"203.0.113.9"}, "203.0.113.9"},
		{"what the client wrote itself does not", proxies, "10.0.0.1:1", []string{"1.2.3.4, 203.0.113.9"}, "203.0.113.9"},
		{"a second header line is the later hop", proxies, "10.0.0.1:1", []string{"1.2.3.4", "203.0.113.9"}, "203.0.113.9"},
		{"trusted hops are stepped over", proxies, "10.0.0.1:1", []string{"1.2.3.4, 203.0.113.9, 10.0.0.7"}, "203.0.113.9"},
		{"nonsense stops the walk", proxies, "10.0.0.1:1", []string{"203.0.113.9, nonsense"}, "10.0.0.1"},
		{"no header leaves the proxy", proxies, "10.0.0.1:1", nil, "10.0.0.1"},
		{"a port is dropped", proxies, "10.0.0.1:1", []string{"203.0.113.9:4711"}, "203.0.113.9"},
		{"mapped peers match", proxies, "[::ffff:10.0.0.1]:1", []string{"203.0.113.9"}, "203.0.113.9"},
		{"IPv6 counts per /64", proxies, "10.0.0.1:1", []string{"2001:db8:1:2:aaaa::1"}, "2001:db8:1:2::/64"},
	} {
		r := httptest.NewRequest("POST", "/api/login", nil)
		r.RemoteAddr = tc.peer
		for _, value := range tc.forwarded {
			r.Header.Add("X-Forwarded-For", value)
		}
		if got := (&Server{trustedProxies: tc.trusted}).clientIP(r); got != tc.want {
			t.Errorf("%s: clientIP = %q, want %q", tc.name, got, tc.want)
		}
	}
}
