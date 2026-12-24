// File overview: What a destination answered to an append, and what it means.

package imapclient

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// appendAnswers is a destination that answers one APPEND after another. "early"
// answers come before the server asks for the text, the others behind it.
func appendAnswers(t *testing.T, answers ...string) (*SyncDestinationSession, *[]string) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	texts := &[]string{}
	go func() {
		defer serverConn.Close()
		_, _ = io.WriteString(serverConn, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		reader := bufio.NewReader(serverConn)
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			tag, _, _ := strings.Cut(line, " ")
			switch {
			case strings.Contains(line, "SEARCH"):
				_, _ = io.WriteString(serverConn, "* SEARCH\r\n"+tag+" OK done\r\n")
			case strings.Contains(line, " APPEND "):
				answer, early := strings.CutPrefix(answers[0], "early ")
				answers = answers[1:]
				if !early {
					var size int
					if _, err := fmt.Sscanf(line[strings.LastIndex(line, "{"):], "{%d}", &size); err != nil {
						t.Errorf("no literal in %q", line)
						return
					}
					_, _ = io.WriteString(serverConn, "+ go ahead\r\n")
					text := make([]byte, size+2)
					if _, err := io.ReadFull(reader, text); err != nil {
						return
					}
					*texts = append(*texts, string(text))
				}
				_, _ = io.WriteString(serverConn, tag+" "+answer+"\r\n")
			default:
				_, _ = io.WriteString(serverConn, tag+" OK done\r\n")
			}
		}
	}()
	c, err := client.New(clientConn)
	if err != nil {
		t.Fatal(err)
	}
	c.ErrorLog = log.New(io.Discard, "", 0)
	t.Cleanup(func() { _ = c.Terminate() })
	c.SetState(imap.SelectedState, &imap.MailboxStatus{Name: "INBOX", UidValidity: 7, UidNext: 1})
	return &SyncDestinationSession{fetcher: &Fetcher{}, client: c, mailbox: "INBOX", uidValidity: 7}, texts
}

func TestAppendReadsWhatTheServerRefusedItFor(t *testing.T) {
	session, texts := appendAnswers(t, "early NO [TOOBIG] Too large", "NO [OVERQUOTA] Full", "BAD Not a message", "OK done")
	send := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := session.AppendMessageWithSyncMarkerAt(ctx, []byte("Subject: x\r\n\r\nbody\r\n"),
			strings.Repeat("ab", 32), time.Now(), time.Now(), []string{imap.SeenFlag})
		return err
	}
	// One connection takes them all: a refusal leaves nothing behind on it.
	for _, want := range []AppendRefusedError{{"TOOBIG", "Too large"}, {"OVERQUOTA", "Full"}, {"", "Not a message"}} {
		var refused AppendRefusedError
		if err := send(); !errors.As(err, &refused) || refused != want {
			t.Fatalf("append error = %v, want %v", err, want)
		}
	}
	var refused AppendRefusedError
	if err := send(); err == nil || errors.As(err, &refused) || !strings.Contains(err.Error(), "could not be confirmed") {
		t.Fatalf("accepted append = %v, want it to look for the copy", err)
	}
	if len(*texts) != 3 || !strings.HasSuffix((*texts)[2], "Subject: x\r\n\r\nbody\r\n\r\n") {
		t.Fatalf("server received %q", *texts)
	}
}

func TestOnlyARefusalOfTheMessageIsItsOwn(t *testing.T) {
	for _, test := range []struct {
		refused             AppendRefusedError
		full, notTheMessage bool
	}{
		{AppendRefusedError{"TOOBIG", "Message exceeds the storage limit"}, false, false},
		{AppendRefusedError{"", "Message too large"}, false, false},
		{AppendRefusedError{"", "Message contains bare newlines"}, false, false},
		{AppendRefusedError{"OVERQUOTA", "Sorry"}, true, true},
		{AppendRefusedError{"", "Quota exceeded (mailbox for user is full)"}, true, true},
		{AppendRefusedError{"TRYCREATE", "No such mailbox"}, false, true},
		{AppendRefusedError{"", "Temporary problem, please try again later"}, false, true},
	} {
		if full, not := test.refused.Full(), test.refused.NotTheMessage(); full != test.full || not != test.notTheMessage {
			t.Errorf("%v: full=%t notTheMessage=%t, want %t %t", test.refused, full, not, test.full, test.notTheMessage)
		}
	}
}
