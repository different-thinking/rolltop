// File overview: Requests the browser had to send again. A phone that cuts the
// connection as the reader leaves the app loses the answer far more often than
// the request, so the browser asks again (frontend lib/deliver.ts) - hours later
// if the app stayed closed. The repeat names the request it repeats, and is given
// the answer that one got: a delete of a thousand messages then watches the run
// already working through them instead of queueing a second one behind it, and a
// read mark from this morning does not undo what the reader did since.

package web

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	// repeatedRequestHeader carries the name the browser gave one decision. It
	// stays the same however often that decision has to be sent.
	repeatedRequestHeader = "X-Rolltop-Request"
	// repeatedRequestKeep covers an app that is opened again the next morning.
	repeatedRequestKeep = 24 * time.Hour
	// repeatedRequestLimit and repeatedRequestMaxBody bound what one user's
	// answers can occupy. They are a few hundred bytes each.
	repeatedRequestLimit     = 512
	repeatedRequestMaxBody   = 64 << 10
	repeatedRequestMaxIDSize = 64
)

// repeatedRequests holds the answers of one server process. They are not worth a
// table: after a restart a repeat is simply carried out, which is what every
// request here is safe for.
type repeatedRequests struct {
	mu    sync.Mutex
	users map[int64]map[string]*repeatedAnswer
}

type repeatedAnswer struct {
	// done is closed once the first request has been answered; the fields below
	// are written before that and only read after it.
	done        chan struct{}
	succeeded   bool
	status      int
	contentType string
	body        []byte
	answeredAt  time.Time
}

// claim returns the answer slot of one request and whether the caller is the
// one who has to fill it.
func (q *repeatedRequests) claim(userID int64, key string) (*repeatedAnswer, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if answer, ok := q.users[userID][key]; ok {
		return answer, false
	}
	if q.users == nil {
		q.users = map[int64]map[string]*repeatedAnswer{}
	}
	if q.users[userID] == nil {
		q.users[userID] = map[string]*repeatedAnswer{}
	}
	answer := &repeatedAnswer{done: make(chan struct{})}
	q.users[userID][key] = answer
	return answer, true
}

// settle publishes what the first request was answered with. Only a success is
// remembered: a refusal decided nothing, so a repeat has to ask for real.
func (q *repeatedRequests) settle(userID int64, key string, answer *repeatedAnswer) {
	q.mu.Lock()
	defer q.mu.Unlock()
	answers := q.users[userID]
	answer.answeredAt = time.Now()
	if !answer.succeeded {
		delete(answers, key)
	}
	close(answer.done)
	kept := 0
	oldestKey := ""
	var oldest time.Time
	for name, other := range answers {
		if other.answeredAt.IsZero() {
			continue
		}
		if time.Since(other.answeredAt) > repeatedRequestKeep {
			delete(answers, name)
			continue
		}
		kept++
		if oldestKey == "" || other.answeredAt.Before(oldest) {
			oldestKey, oldest = name, other.answeredAt
		}
	}
	if kept > repeatedRequestLimit {
		delete(answers, oldestKey)
	}
	if len(answers) == 0 {
		delete(q.users, userID)
	}
}

// answerRecorder passes an answer through and keeps a copy of it.
type answerRecorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (a *answerRecorder) WriteHeader(status int) {
	if a.status == 0 {
		a.status = status
	}
	a.ResponseWriter.WriteHeader(status)
}

func (a *answerRecorder) Write(p []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	if a.body.Len() <= repeatedRequestMaxBody {
		a.body.Write(p)
	}
	return a.ResponseWriter.Write(p)
}

// answerOnce carries a request out the first time it arrives and gives every
// repeat of it the same answer, waiting for it if the first one is still
// working. A request without a name is served as it always was.
func (s *Server) answerOnce(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	id := strings.TrimSpace(r.Header.Get(repeatedRequestHeader))
	cu, signedIn := current(r)
	if id == "" || len(id) > repeatedRequestMaxIDSize || !signedIn {
		next(w, r)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	key := r.Method + " " + r.URL.Path + " " + id
	for {
		answer, first := s.repeated.claim(cu.User.ID, key)
		if first {
			s.answerFirst(w, r, next, cu.User.ID, key, answer)
			return
		}
		select {
		case <-answer.done:
		case <-r.Context().Done():
			http.Error(w, "request canceled", http.StatusRequestTimeout)
			return
		}
		if answer.succeeded {
			// The repeat may be a message with its attachments. A browser takes a
			// connection closed in the middle of its upload for a failure and never
			// sees the answer, so the rest is read first (limitRequestBody bounds it).
			_, _ = io.Copy(io.Discard, r.Body)
			if answer.contentType != "" {
				w.Header().Set("Content-Type", answer.contentType)
			}
			w.WriteHeader(answer.status)
			_, _ = w.Write(answer.body)
			return
		}
	}
}

func (s *Server) answerFirst(w http.ResponseWriter, r *http.Request, next http.HandlerFunc, userID int64, key string, answer *repeatedAnswer) {
	recorder := &answerRecorder{ResponseWriter: w}
	// Settled on the way out whatever happens, a panic included: a repeat may
	// already be waiting for it. `succeeded` is only set by a finished handler.
	defer s.repeated.settle(userID, key, answer)
	next(recorder, r)
	answer.status = recorder.status
	answer.contentType = recorder.Header().Get("Content-Type")
	answer.body = recorder.body.Bytes()
	answer.succeeded = recorder.status >= 200 && recorder.status < 300 && recorder.body.Len() <= repeatedRequestMaxBody
}
