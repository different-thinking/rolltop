// File overview: A destination append must end with its caller's deadline.

package imapclient

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/store"
)

// TestAppendWithSyncMarkerEndsWithItsContext covers a destination that accepts
// the marker search and then never answers again.
func TestAppendWithSyncMarkerEndsWithItsContext(t *testing.T) {
	for _, silentOn := range []string{"SEARCH", "APPEND"} {
		t.Run(silentOn, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				_, _ = io.WriteString(serverConn, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
				reader := bufio.NewReader(serverConn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					if strings.Contains(line, silentOn) {
						_, _ = io.Copy(io.Discard, reader)
						return
					}
					tag, _, _ := strings.Cut(line, " ")
					if strings.Contains(line, "SEARCH") {
						_, _ = io.WriteString(serverConn, "* SEARCH\r\n")
					}
					_, _ = io.WriteString(serverConn, tag+" OK done\r\n")
				}
			}()
			c, err := client.New(clientConn)
			if err != nil {
				t.Fatal(err)
			}
			c.ErrorLog = log.New(io.Discard, "", 0)
			t.Cleanup(func() { _ = c.Terminate() })
			c.SetState(imap.SelectedState, &imap.MailboxStatus{Name: "INBOX", UidValidity: 7, UidNext: 1})
			session := &SyncDestinationSession{fetcher: &Fetcher{}, client: c, mailbox: "INBOX", uidValidity: 7}

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := session.AppendMessageWithSyncMarkerAt(ctx, []byte("Subject: x\r\n\r\nbody\r\n"),
					strings.Repeat("ab", 32), time.Now(), time.Now(), nil)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("append to a silent server reported success")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("append outlived its context")
			}
		})
	}
}

// TestLoginWithANonASCIIPasswordEndsWithItsConnection covers a server that hangs
// up on the LOGIN line. Such a password goes out as a literal and waits for a
// go-ahead that no longer comes.
func TestLoginWithANonASCIIPasswordEndsWithItsConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "* OK [CAPABILITY IMAP4rev1] ready\r\n")
		reader := bufio.NewReader(conn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil || strings.Contains(line, "LOGIN") {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			_, _ = io.WriteString(conn, "* CAPABILITY IMAP4rev1\r\n"+tag+" OK done\r\n")
		}
	}()
	key := bytes.Repeat([]byte{7}, 32)
	password, err := mmcrypto.EncryptString(key, "geheimü")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().(*net.TCPAddr)
	done := make(chan error, 1)
	go func() {
		_, err := (&Fetcher{MasterKey: key}).login(store.MailAccount{Host: address.IP.String(), Port: address.Port,
			Username: "reader", EncryptedPassword: password})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a login the server hung up on was reported as done")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the login outlived its connection")
	}
}
