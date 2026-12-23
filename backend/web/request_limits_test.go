// File overview: Tests for the bounds on a request body.

package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"rolltop/backend/store"
)

func TestAnonymousRequestBodyIsBounded(t *testing.T) {
	s := &Server{}
	var read int64
	var readErr error
	handler := s.limitRequestBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		read, readErr = io.Copy(io.Discard, r.Body)
	}))
	big := make([]byte, anonymousMaxRequestBytes+10)

	// A declared length is refused before anything is read.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("POST", "/api/login", bytes.NewReader(big)))
	if rec.Code != http.StatusRequestEntityTooLarge || read != 0 {
		t.Fatalf("declared: status %d after reading %d bytes", rec.Code, read)
	}

	// An undeclared one is cut off at the limit.
	req := httptest.NewRequest("POST", "/api/login", io.NopCloser(bytes.NewReader(big)))
	req.ContentLength = -1
	handler.ServeHTTP(httptest.NewRecorder(), req)
	var tooLarge *http.MaxBytesError
	if !errors.As(readErr, &tooLarge) || read > anonymousMaxRequestBytes {
		t.Fatalf("undeclared: read %d bytes, err %v", read, readErr)
	}

	// A signed-in reader may send a message with attachments.
	req = httptest.NewRequest("POST", "/api/compose", bytes.NewReader(big))
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, currentUser{User: store.User{ID: 1}}))
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if readErr != nil || read != int64(len(big)) {
		t.Fatalf("signed in: read %d bytes, err %v", read, readErr)
	}

	// One whose session the store could not answer for is not a stranger.
	req = httptest.NewRequest("POST", "/api/compose", bytes.NewReader(big))
	req = req.WithContext(context.WithValue(req.Context(), sessionErrorContextKey, errors.New("store is away")))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || read != int64(len(big)) {
		t.Fatalf("unanswered session: status %d after %d bytes", rec.Code, read)
	}
}

// The deadline on a body must be gone once the body is through. net/http keeps
// a read open while a handler works, and a deadline left on it cancels the
// request - which would end every handler slower than the body's own limit.
func TestBodyDeadlineDoesNotReachIntoTheHandler(t *testing.T) {
	var ctxErr error
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := &timedBody{body: r.Body, conn: http.NewResponseController(w), deadline: time.Now().Add(100 * time.Millisecond)}
		_, _ = io.Copy(io.Discard, body)
		select {
		case <-r.Context().Done():
			ctxErr = r.Context().Err()
		case <-time.After(300 * time.Millisecond):
		}
	}))
	defer server.Close()
	resp, err := http.Post(server.URL, "text/plain", bytes.NewReader([]byte("body")))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if ctxErr != nil {
		t.Fatalf("handler was cancelled by the body's deadline: %v", ctxErr)
	}
}

func TestStalledBodyEndsAtItsDeadline(t *testing.T) {
	done := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, &timedBody{body: r.Body, conn: http.NewResponseController(w), deadline: time.Now().Add(50 * time.Millisecond)})
		done <- err
	}))
	defer server.Close()
	conn, err := net.Dial("tcp", server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 10\r\n\r\nabc")
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a body that never finished was read as complete")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stalled body held its request open")
	}
}
