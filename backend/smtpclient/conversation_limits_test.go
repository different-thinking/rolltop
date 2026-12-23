package smtpclient

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"rolltop/backend/smtplog"
)

func TestReplyWithoutAnEndIsCutOff(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(20 * time.Second))
	go func() {
		defer server.Close()
		line := "220-" + strings.Repeat("x", 1000) + "\r\n"
		for {
			if _, err := io.WriteString(server, line); err != nil {
				return
			}
		}
	}()
	if _, err := newConversation(client, "smtp.example.test", false, &smtplog.Recording{}); !errors.Is(err, errReplyTooLong) {
		t.Fatalf("err = %v, want the reply limit", err)
	}
}

func TestEnvelopeAddressCannotLeaveItsBrackets(t *testing.T) {
	for address, ok := range map[string]bool{
		"a@example.test": true, "": true, "ü@example.test": true,
		"a> SIZE=1 <b@example.test": false, "a b@example.test": false, "a\tb@example.test": false, "a>@example.test": false,
	} {
		if err := validateMailbox(address); (err == nil) != ok {
			t.Errorf("%q: err = %v, want accepted = %t", address, err, ok)
		}
	}
}
