// File overview: Which network addresses this server may be talked into
// connecting to. One list, for every place that takes a host name from outside.

// Package netguard tells public addresses from everything else.
package netguard

import (
	"errors"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
)

// blockedNets are the IANA special-purpose ranges the net.IP helpers below do
// not recognise but that must still never be dialed: reaching one turns a
// fetch of somebody else's URL into a request against shared, reserved, or
// documentation space. Loopback, RFC1918/ULA private, link-local, multicast, and unspecified
// addresses are handled by the method checks in Private.
var blockedNets = parseCIDRs(
	// IPv4 -- IANA IPv4 Special-Purpose Address Registry
	"0.0.0.0/8",       // "this host on this network"
	"100.64.0.0/10",   // shared address space (carrier-grade NAT)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1 (documentation)
	"192.88.99.0/24",  // 6to4 relay anycast (deprecated)
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // TEST-NET-2 (documentation)
	"203.0.113.0/24",  // TEST-NET-3 (documentation)
	"240.0.0.0/4",     // reserved / future use (includes 255.255.255.255)
	// IPv6 -- IANA IPv6 Special-Purpose Address Registry
	"2002::/16",      // 6to4 (embeds an IPv4 target that could be internal)
	"64:ff9b::/96",   // NAT64 (embeds an IPv4 target that could be internal)
	"64:ff9b:1::/48", // NAT64 for local use
	"2001::/32",      // Teredo (embeds an IPv4 target that could be internal)
	"100::/64",       // discard-only
	"2001:db8::/32",  // documentation
	"fec0::/10",      // deprecated site-local
)

func parseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("netguard: invalid blocked CIDR " + c + ": " + err.Error())
		}
		nets = append(nets, n)
	}
	return nets
}

// Private reports whether an address is not a public one. An IPv4-mapped IPv6
// address is matched against the IPv4 ranges too (net.IPNet.Contains folds it to
// its v4 form), so encoding a private v4 as ::ffff:a.b.c.d does not slip past.
func Private(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range blockedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ErrPrivateMailServer is what a mail connection fails with when the
// installation keeps users' mail servers off its own network.
var ErrPrivateMailServer = errors.New("this server does not connect to mail servers on a private network")

var blockPrivateMail atomic.Bool

// BlockPrivateMailServers decides whether accounts may name a mail server on a
// private address. It is a property of the installation rather than of one
// client, because the plugins open mail connections of their own.
func BlockPrivateMailServers(block bool) { blockPrivateMail.Store(block) }

// MailDialControl is the net.Dialer Control of every IMAP and SMTP connection.
// It sees the address the socket is about to connect to, after the name was
// resolved, so a name that answers differently the second time gains nothing.
func MailDialControl(_, address string, _ syscall.RawConn) error {
	if !blockPrivateMail.Load() {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	host, _, _ = strings.Cut(host, "%")
	if Private(net.ParseIP(host)) {
		return ErrPrivateMailServer
	}
	return nil
}

// sharedAddresses is the range overlay networks such as Tailscale hand out. It
// is not routed on the internet.
var sharedAddresses = parseCIDRs("100.64.0.0/10")[0]

// LocalAddress reports whether an address stays off the internet: this machine
// or a private network. It is narrower than Private, which also covers ranges
// that carry a public address inside them.
func LocalAddress(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || sharedAddresses.Contains(ip)
}

// LocalHost reports whether a configured host looks like one that stays off the
// internet: a local address, or a name only a local network resolves. It answers
// for a name without asking anybody, so it is good for advice while an account
// is saved; whether a password travels unencrypted is decided by LocalAddress
// for the address that was connected to.
func LocalHost(host string) bool {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	host, _, _ = strings.Cut(host, "%")
	if host == "" {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return LocalAddress(ip)
	}
	if !strings.Contains(host, ".") {
		// Some resolvers read a bare number as an IPv4 address.
		_, err := strconv.ParseUint(host, 0, 64)
		return err != nil && !strings.Contains(host, ":")
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}
