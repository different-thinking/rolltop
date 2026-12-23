package netguard

import (
	"net"
	"testing"
)

func TestPrivateBlocksInternalAndSpecialPurpose(t *testing.T) {
	blocked := []string{
		"127.0.0.1",       // loopback
		"10.1.2.3",        // RFC1918
		"172.16.0.1",      // RFC1918
		"192.168.1.1",     // RFC1918
		"169.254.10.10",   // link-local
		"0.0.0.0",         // unspecified
		"0.1.2.3",         // "this network" /8
		"100.64.0.1",      // CGNAT
		"100.127.255.254", // CGNAT upper edge
		"192.0.0.1",       // IETF protocol assignments
		"192.0.2.5",       // TEST-NET-1
		"198.18.0.1",      // benchmarking
		"198.51.100.5",    // TEST-NET-2
		"203.0.113.5",     // TEST-NET-3
		"240.0.0.1",       // reserved
		"255.255.255.255", // limited broadcast
		"224.0.0.1",       // multicast
		"::1",             // IPv6 loopback
		"fe80::1",         // IPv6 link-local
		"fc00::1",         // IPv6 ULA
		"::ffff:10.0.0.1", // IPv4-mapped private
		"64:ff9b::7f00:1", // NAT64 wrapping 127.0.0.1
		"2002:a00:1::1",   // 6to4 wrapping 10.0.0.1
		"2001:db8::1",     // IPv6 documentation
	}
	for _, s := range blocked {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("test address %q did not parse", s)
		}
		if !Private(ip) {
			t.Errorf("Private(%s) = false, want blocked", s)
		}
	}

	allowed := []string{
		"8.8.8.8",
		"1.1.1.1",
		"93.184.216.34", // example.com
		"2606:2800:220:1::1",
	}
	for _, s := range allowed {
		ip := net.ParseIP(s)
		if ip == nil {
			t.Fatalf("test address %q did not parse", s)
		}
		if Private(ip) {
			t.Errorf("Private(%s) = true, want allowed", s)
		}
	}
}

func TestMailDialControlFollowsTheInstallation(t *testing.T) {
	defer BlockPrivateMailServers(false)
	dial := func(address string) error { return MailDialControl("tcp", address, nil) }
	if err := dial("127.0.0.1:143"); err != nil {
		t.Fatalf("private mail server refused by default: %v", err)
	}
	BlockPrivateMailServers(true)
	for _, address := range []string{"127.0.0.1:143", "10.0.0.5:5432", "[::1]:25", "[fe80::1%eth0]:25", "[::ffff:192.168.0.1]:993"} {
		if err := dial(address); err != ErrPrivateMailServer {
			t.Errorf("%s: %v, want refused", address, err)
		}
	}
	if err := dial("8.8.8.8:993"); err != nil {
		t.Errorf("public mail server refused: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if conn, err := (&net.Dialer{Control: MailDialControl}).Dial("tcp", listener.Addr().String()); err == nil {
		conn.Close()
		t.Fatal("a dialer with the control reached a private address")
	}
}

func TestLocalHost(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "127.0.0.1": true, "[::1]": true, "192.168.1.2": true, "dovecot": true, "mail.lan": true, "100.100.1.2": true, "::ffff:10.0.0.1": true, "64:ff9b::808:808": false, "nas.local": true,
		"fe80::1%eth0": true, "mail1": true,
		"2606:2800:220:1::1%eth0": false, "[2606:2800:220:1::1%1]": false, "1:2": false, "134744072": false, "0x08080808": false, "%eth0": false,
		"": false, "imap.gmail.com": false, "8.8.8.8": false, "local.example.com": false,
	} {
		if got := LocalHost(host); got != want {
			t.Errorf("LocalHost(%q) = %t, want %t", host, got, want)
		}
	}
}
