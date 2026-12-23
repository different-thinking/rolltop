package imapclient

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
)

func scriptedServer(t *testing.T, greeting string, answer func(tag, command string) string) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = serverConn.Close(); _ = clientConn.Close() })
	go func() {
		if _, err := io.WriteString(serverConn, greeting); err != nil {
			return
		}
		buf := make([]byte, 4096)
		for {
			n, err := serverConn.Read(buf)
			if err != nil {
				return
			}
			tag, command, _ := strings.Cut(strings.TrimSpace(string(buf[:n])), " ")
			if _, err := io.WriteString(serverConn, answer(tag, command)); err != nil {
				return
			}
		}
	}()
	_ = clientConn.SetDeadline(time.Now().Add(10 * time.Second))
	return clientConn
}

func TestLiteralLimitIsInForce(t *testing.T) {
	conn := scriptedServer(t, "* OK [CAPABILITY IMAP4rev1] ready\r\n", func(tag, command string) string {
		// Announced and never delivered: without a limit the client allocates
		// the announced size and waits for it.
		return "* LIST () \"/\" {4000000000}\r\n" + tag + " OK done\r\n"
	})
	c, err := newBoundedClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	if !setMaxLiteral(c, maxIMAPLiteralBytes) {
		t.Fatal("go-imap no longer has the field the literal limit is set on")
	}
	done := make(chan error, 1)
	go func() { done <- c.Noop() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the command succeeded on a connection that lost its place")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("the client waited for an announced literal beyond the limit")
	}
}

// What follows a refused announcement is somebody's mail, not the server.
func TestRefusedLiteralIsNotReadAsAnswers(t *testing.T) {
	conn := scriptedServer(t, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n", func(tag, command string) string {
		if strings.HasPrefix(command, "EXAMINE") {
			return "* 1 EXISTS\r\n" + tag + " OK selected\r\n"
		}
		return "* 1 FETCH (UID 7 BODY[] {4000000000}\r\nSubject: long\r\n" +
			"* 2 FETCH (UID 8 BODY[] {5}\r\nother)\r\n" + tag + " OK done\r\n"
	})
	c, err := newBoundedClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Select("INBOX", true); err != nil {
		t.Fatal(err)
	}
	set := new(imap.SeqSet)
	set.AddNum(7)
	messages := make(chan *imap.Message, 4)
	if err := c.UidFetch(set, []imap.FetchItem{imap.FetchUid}, messages); err == nil {
		t.Error("the fetch reported success")
	}
	for msg := range messages {
		t.Errorf("text inside a message became message UID %d", msg.Uid)
	}
}

func TestPasswordNeedsTLSOutsideTheLocalNetwork(t *testing.T) {
	for name, test := range map[string]struct {
		host, address string
		want          bool
	}{
		"public server":        {"imap.example.com", "192.0.2.10:143", false},
		"local name":           {"mail.lan", "192.0.2.10:143", true},
		"name of a LAN server": {"mail.example.com", "192.168.1.5:143", true},
		"this machine":         {"127.0.0.1", "127.0.0.1:143", true},
	} {
		address, err := net.ResolveTCPAddr("tcp", test.address)
		if err != nil {
			t.Fatal(err)
		}
		if got := plainLoginAllowed(test.host, address); got != test.want {
			t.Errorf("%s: allowed = %t, want %t", name, got, test.want)
		}
	}
}

func TestLiteralBeforeLoginIsRefused(t *testing.T) {
	for name, greeting := range map[string]string{
		"greeting": "* OK [X {4000000000}\r\n",
		"small":    "* OK [X {12+}\r\n",
	} {
		conn := scriptedServer(t, greeting, func(string, string) string { return "" })
		if _, err := newBoundedClient(conn); err == nil {
			t.Errorf("%s: a literal before login was accepted", name)
		}
	}
	guard := &greetingConn{Conn: scriptedServer(t, "", nil)}
	guard.digits = 2 // "{12" arrived with the previous read
	client, server := net.Pipe()
	defer client.Close()
	guard.Conn = client
	go func() { _, _ = io.WriteString(server, "34}\r\n"); _ = server.Close() }()
	if _, err := guard.Read(make([]byte, 16)); err != errGreetingLiteral {
		t.Fatalf("an announcement split over two reads answered %v", err)
	}
}

func TestOrdinaryGreetingPasses(t *testing.T) {
	conn := scriptedServer(t, "* OK {host} server {} ready {a1}\r\n", func(tag, _ string) string {
		return "* CAPABILITY IMAP4rev1\r\n" + tag + " OK done\r\n"
	})
	c, err := newBoundedClient(conn)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := c.Support("IMAP4rev1"); err != nil || !ok {
		t.Fatalf("capability after the greeting: %t, %v", ok, err)
	}
}
