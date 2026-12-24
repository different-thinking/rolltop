package smtpclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"rolltop/backend/store"
)

// A send may be repeated only when nothing was delivered, and the one moment
// nobody can tell is between the end of the message and the server's reply.
func TestSendRawTellsAnUnknownDeliveryFromARefusedOne(t *testing.T) {
	for _, test := range []struct {
		name     string
		dataTo   string // the reply to DATA, empty to hang up instead
		finalTo  string // the reply to the message, empty to hang up instead
		unknown  bool
		contains string
	}{
		{name: "hung up after the message", dataTo: "354 go on\r\n", unknown: true, contains: "finish SMTP message"},
		{name: "refused the message", dataTo: "354 go on\r\n", finalTo: "554 no thanks\r\n", contains: "554"},
		{name: "hung up before the message", contains: "SMTP DATA"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				_ = serverConn.SetDeadline(time.Now().Add(2 * time.Second))
				reader := bufio.NewReader(serverConn)
				fmt.Fprint(serverConn, "220 ready\r\n")
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if !strings.HasPrefix(line, "DATA") {
						fmt.Fprint(serverConn, "250 ok\r\n")
						continue
					}
					if test.dataTo == "" {
						return
					}
					fmt.Fprint(serverConn, test.dataTo)
					for line != ".\r\n" {
						if line, err = reader.ReadString('\n'); err != nil {
							return
						}
					}
					fmt.Fprint(serverConn, test.finalTo)
					return
				}
			}()
			conn := &smtpIdleDeadlineConn{Conn: clientConn, timeout: time.Second}
			err := sendRawOnConn(context.Background(), store.MailAccount{Email: "a@example.test", SMTPHost: "smtp.example.test"},
				nil, []string{"b@example.test"}, []byte("Subject: x\r\n\r\nbody\r\n"), conn, nil)
			if err == nil || !strings.Contains(err.Error(), test.contains) {
				t.Fatalf("err = %v, want it to mention %q", err, test.contains)
			}
			var unknown *DeliveryUnknownError
			if errors.As(err, &unknown) != test.unknown {
				t.Fatalf("err = %v (%T), want unknown = %t", err, err, test.unknown)
			}
		})
	}
}
