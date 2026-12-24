// File overview: Which failed logins are the password's fault.

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"

	"rolltop/backend/googletoken"
)

func TestOnlyARefusedPasswordIsPausedForLikeOne(t *testing.T) {
	login := func(host string, err error) error {
		return googletoken.AuthError{Err: fmt.Errorf("login to IMAP server %s:993: %w", host, err)}
	}
	reset := &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
	for name, test := range map[string]struct {
		err     error
		refused bool
		message string
	}{
		"wrong password":         {login("imap.example.com", errors.New("Invalid credentials (Failure)")), true, "IMAP authentication failed. Check the username and app password."},
		"wrong password, code":   {errors.New("NO [AUTHENTICATIONFAILED] Authentication failed."), true, "IMAP authentication failed. Check the username and app password."},
		"locked for its logins":  {login("imap.example.com", errors.New("Too many login attempts, please try again later")), true, "IMAP authentication failed. Check the username and app password."},
		"what was stored":        {errors.New("IMAP authentication failed. Check the username and app password."), true, "IMAP authentication failed. Check the username and app password."},
		"host spells a failure":  {login("unavailable.example.com", errors.New("Invalid credentials")), true, "IMAP authentication failed. Check the username and app password."},
		"connection closed":      {login("imap.example.com", errors.New("imap: connection closed")), false, "The IMAP server could not be reached."},
		"connection reset":       {login("imap.example.com", reset), false, "The IMAP server could not be reached."},
		"connection ended":       {login("imap.example.com", io.ErrUnexpectedEOF), false, "The IMAP server could not be reached."},
		"login timed out":        {login("imap.example.com", context.DeadlineExceeded), false, "The IMAP server timed out."},
		"login checked later":    {login("imap.example.com", errors.New("[UNAVAILABLE] Temporary authentication failure.")), false, "The IMAP server could not complete the request."},
		"host is called login":   {fmt.Errorf("connect TLS to IMAP server login.example.com:993: %w", syscall.ECONNREFUSED), false, "The IMAP server could not be reached."},
		"certificate of a login": {fmt.Errorf("connect TLS to IMAP server login.example.com:993: %w", &tls.CertificateVerificationError{Err: errors.New("x509: certificate has expired")}), false, "The IMAP server's TLS connection could not be verified."},
		"shutdown while logging": {login("imap.example.com", context.Canceled), false, "The IMAP operation was canceled."},
	} {
		if got := isRemoteAuthenticationError(test.err); got != test.refused {
			t.Errorf("%s: refused = %t, want %t", name, got, test.refused)
		}
		if got := sanitizeRemoteError(test.err); got != test.message {
			t.Errorf("%s: message = %q, want %q", name, got, test.message)
		}
	}
}
