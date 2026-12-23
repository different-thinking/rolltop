// File overview: A ceiling on what one IMAP response may announce.
//
// An IMAP server states the length of a string before sending it, and go-imap
// allocates that length before reading a byte of it -- up to 4 GB. The library
// has a limit for exactly this (imap.Reader.MaxLiteralSize) and its client
// offers no way to set it, so this file does. The server is one a user typed
// in, or one somebody else runs, and neither gets to size this process.

package imapclient

import (
	"bytes"
	"errors"
	"log"
	"net"
	"os"
	"reflect"
	"sync/atomic"
	"unsafe"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// maxIMAPLiteralBytes is above the largest message any mail host accepts.
const maxIMAPLiteralBytes = 256 << 20

var (
	errGreetingLiteral = errors.New("IMAP server announced a literal before login")
	errNoLiteralLimit  = errors.New("cannot limit the size of IMAP literals with this go-imap version")
)

// newBoundedClient is client.New with the literal limit in force. The limit can
// only be set on a finished client, and New already talks to the server, so
// until then the connection refuses announcements altogether: nothing a server
// says before the login needs one.
func newBoundedClient(conn net.Conn) (*client.Client, error) {
	guard := &greetingConn{Conn: conn}
	c, err := client.New(guard)
	if err != nil {
		return c, err
	}
	logger, ok := c.ErrorLog.(*log.Logger)
	if !ok || !setMaxLiteral(c, maxIMAPLiteralBytes) {
		terminateClient(c)
		return nil, errNoLiteralLimit
	}
	logger.SetOutput(&refusedLiteralWatch{client: c, conn: guard})
	// After the limit, never before it: the client's reader goroutine is
	// running, and passing through this flag is what makes it see the limit.
	guard.limited.Store(true)
	return c, nil
}

// setMaxLiteral reaches the reader the client keeps to itself. go-imap v1 is
// finished and gets no such option any more; TestLiteralLimitIsInForce fails if
// a release ever moves the field.
func setMaxLiteral(c *client.Client, limit uint32) bool {
	field := reflect.ValueOf(c).Elem().FieldByName("conn")
	if !field.IsValid() || field.Type() != reflect.TypeOf((*imap.Conn)(nil)) {
		return false
	}
	conn := *(**imap.Conn)(unsafe.Pointer(field.UnsafeAddr()))
	if conn == nil || conn.Reader == nil {
		return false
	}
	conn.Reader.MaxLiteralSize = limit
	return true
}

// refusedLiteralWatch ends a connection whose literal the limit refused. go-imap
// skips the announcement and reads on, so the text of an oversized message would
// be taken for the server's own answers. Its error log is the one place that
// hears of it: the reader goroutine writes the line before it parses anything
// more, and stops at the logout state even with bytes left in its buffer.
type refusedLiteralWatch struct {
	client *client.Client
	conn   net.Conn
}

func (w *refusedLiteralWatch) Write(line []byte) (int, error) {
	if bytes.Contains(line, []byte("literal exceeding maximum size")) || bytes.Contains(line, []byte("cannot parse literal length")) {
		w.client.SetState(imap.LogoutState, nil)
		_ = w.conn.Close()
	}
	return os.Stderr.Write(line)
}

// greetingConn fails a read that would complete a literal announcement,
// "{123}", for as long as the limit is not set. The scan carries over from one
// read to the next, because the server decides where they are split.
type greetingConn struct {
	net.Conn
	limited atomic.Bool
	// digits is 0 outside a brace, 1 after "{", 2 once digits followed.
	digits int
}

func (c *greetingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if c.limited.Load() {
		return n, err
	}
	for i, b := range p[:n] {
		switch {
		case b == '{':
			c.digits = 1
		case c.digits > 0 && b >= '0' && b <= '9':
			c.digits = 2
		case c.digits == 2 && b == '+':
		case c.digits == 2 && b == '}':
			return i, errGreetingLiteral
		default:
			c.digits = 0
		}
	}
	return n, err
}
