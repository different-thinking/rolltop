// File overview: An APPEND that reads the server's whole answer.

package imapclient

import (
	"fmt"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-imap/responses"
)

// AppendRefusedError is a server's NO or BAD to one APPEND. A connection that
// broke, or a server that did not answer, is never one.
type AppendRefusedError struct {
	// Code is the RFC 5530 response code, in capitals and often empty.
	Code string
	Info string
}

// What servers without response codes write. Whatever these miss still has to be
// told apart by whether the destination takes other mail.
var (
	appendRefusedFull   = []string{"quota", "mailbox full", "mailbox is full", "no space", "not enough space", "insufficient", "disk", "storage"}
	appendRefusedForNow = []string{"temporar", "try again", "try later", "unavailable", "too many", "rate limit", "throttl"}
)

func (e AppendRefusedError) Error() string {
	if e.Code == "" {
		return "append refused: " + e.Info
	}
	return fmt.Sprintf("append refused: [%s] %s", e.Code, e.Info)
}

// Full reports a destination without room. It says so to large messages first
// and goes on taking small ones, so what it accepts next proves nothing.
func (e AppendRefusedError) Full() bool {
	if e.Code == "OVERQUOTA" {
		return true
	}
	return e.Code != "TOOBIG" && containsAny(strings.ToLower(e.Info), appendRefusedFull)
}

// NotTheMessage reports a refusal that is about the folder, the account or the
// state of the server, and would meet any other message as well.
func (e AppendRefusedError) NotTheMessage() bool {
	if e.Full() {
		return true
	}
	switch e.Code {
	case "TOOBIG":
		return false
	case "TRYCREATE", "NONEXISTENT", "NOPERM", "READ-ONLY", "UNAVAILABLE", "INUSE", "SERVERBUG",
		"CONTACTADMIN", "AUTHORIZATIONFAILED", "AUTHENTICATIONFAILED", "EXPIRED", "PRIVACYREQUIRED", "THROTTLED":
		return true
	}
	return containsAny(strings.ToLower(e.Info), appendRefusedForNow)
}

// appendAndReadAnswer appends one message. client.Append loses the answer of a
// server that refuses a message by its size, before it asks for the text, and
// drops the response code of every other refusal. The text goes out here the way
// the replies of an AUTHENTICATE do: when the server asks for it.
func appendAndReadAnswer(c *client.Client, mailbox string, flags []string, date time.Time, raw []byte) error {
	command := (&commands.Append{Mailbox: mailbox, Flags: flags, Date: date}).Command()
	command.Arguments[len(command.Arguments)-1] = imap.RawString(fmt.Sprintf("{%d}", len(raw)))
	status, err := c.Execute(command, &appendUpload{
		// In one piece: a refusal may arrive while the text is still on its way,
		// and the line it belongs to has to end before the next command.
		text: append(raw, '\r', '\n'), replies: make(chan []byte, 1),
	})
	if err != nil {
		return err
	}
	if status.Type == imap.StatusRespNo || status.Type == imap.StatusRespBad {
		return AppendRefusedError{Code: string(status.Code), Info: status.Info}
	}
	return status.Err()
}

type appendUpload struct {
	text    []byte
	replies chan []byte
}

func (u *appendUpload) Replies() <-chan []byte { return u.replies }

func (u *appendUpload) Handle(resp imap.Resp) error {
	if _, ok := resp.(*imap.ContinuationReq); !ok || u.text == nil {
		return responses.ErrUnhandled
	}
	u.replies <- u.text
	u.text = nil
	return nil
}
