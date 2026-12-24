// File overview: Ending an upload, or a login, whose connection is gone.

package imapclient

import (
	"reflect"
	"unsafe"

	"github.com/emersion/go-imap/client"
)

// watchLiteralWait covers one command that sends a literal: a message, or a user
// name or password with letters beyond ASCII. go-imap sends the size, then waits
// for the server's go-ahead on a channel nothing answers once the connection is
// closed: closing it, which ends every other command, left this one waiting
// forever. The returned function must run when the command ends.
func watchLiteralWait(c *client.Client) func() {
	continues, ok := literalGoAhead(c)
	if !ok {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
			return
		case <-c.LoggedOut():
		}
		select {
		case <-done:
		case continues <- false:
		}
	}()
	return func() { close(done) }
}

// literalGoAhead reaches the channel the client keeps to itself, the way
// setMaxLiteral reaches its reader. TestLoginWithANonASCIIPasswordEndsWithItsConnection
// fails if a release ever moves the field.
func literalGoAhead(c *client.Client) (chan<- bool, bool) {
	if c == nil {
		return nil, false
	}
	field := reflect.ValueOf(c).Elem().FieldByName("continues")
	if !field.IsValid() || field.Type() != reflect.TypeOf((chan<- bool)(nil)) {
		return nil, false
	}
	continues := *(*chan<- bool)(unsafe.Pointer(field.UnsafeAddr()))
	return continues, continues != nil
}
