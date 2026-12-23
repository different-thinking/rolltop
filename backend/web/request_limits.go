// File overview: How much a request may send and how long it may take to.

package web

import (
	"io"
	"net/http"
	"time"
)

const (
	// anonymousMaxRequestBytes bounds what somebody who is not signed in may
	// send. Everything open to them is a small form.
	anonymousMaxRequestBytes int64 = 1 << 20
	// signedInMaxRequestBytes leaves the largest upload the app offers, a
	// message with attachments, its own limit to report.
	signedInMaxRequestBytes = composeMaxRequestBytes + 1<<20
	// maxJSONBodyBytes bounds a body that is decoded into memory in one piece.
	maxJSONBodyBytes int64 = 32 << 20

	// requestBodyIdle is how long a body may stand still, and
	// anonymousBodyDeadline how long one from a stranger may take in all: a
	// body fed a byte at a time otherwise holds its connection for free.
	requestBodyIdle       = time.Minute
	anonymousBodyDeadline = time.Minute
)

// limitRequestBody bounds every request body in bytes and in time before a
// handler sees it. http.Server's own ReadTimeout cannot do the second half: it
// runs on into the handler, where it would cancel an event stream or a slow
// move that has long finished reading.
func (s *Server) limitRequestBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body := &timedBody{body: r.Body, conn: http.NewResponseController(w)}
		limit := signedInMaxRequestBytes
		// A session that could not be looked up is not a stranger: the route
		// answers for it, and "too large" would send its owner away.
		if _, ok := current(r); !ok && !sessionLookupFailed(r) {
			limit = anonymousMaxRequestBytes
			body.deadline = time.Now().Add(anonymousBodyDeadline)
		}
		if r.ContentLength > limit {
			w.Header().Set("Connection", "close")
			writeAPIError(w, http.StatusRequestEntityTooLarge, "The request is too large.")
			return
		}
		body.extend()
		r.Body = http.MaxBytesReader(w, body, limit)
		next.ServeHTTP(w, r)
	})
}

// timedBody moves the connection's read deadline along with the body and lifts
// it once the body is through, so it never reaches into the handler's own time.
type timedBody struct {
	body     io.ReadCloser
	conn     *http.ResponseController
	deadline time.Time
}

func (b *timedBody) extend() {
	until := time.Now().Add(requestBodyIdle)
	if !b.deadline.IsZero() && b.deadline.Before(until) {
		until = b.deadline
	}
	_ = b.conn.SetReadDeadline(until)
}

func (b *timedBody) Read(p []byte) (int, error) {
	b.extend()
	n, err := b.body.Read(p)
	if err == io.EOF {
		_ = b.conn.SetReadDeadline(time.Time{})
	}
	return n, err
}

func (b *timedBody) Close() error { return b.body.Close() }
