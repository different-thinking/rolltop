package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"rolltop/backend/store"
)

func repeatedRequest(server *Server, userID int64, path, id string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, nil)
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, currentUser{User: store.User{ID: userID}}))
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: "repeat"})
	req.Header.Set("X-CSRF-Token", server.csrfForBase("repeat"))
	if id != "" {
		req.Header.Set(repeatedRequestHeader, id)
	}
	return req
}

func TestAnswerOnceTellsOneDecisionFromAnother(t *testing.T) {
	server := &Server{masterKey: []byte("0123456789abcdef0123456789abcdef")}
	calls := 0
	status := http.StatusOK
	ask := func(userID int64, path, id string) string {
		res := httptest.NewRecorder()
		server.answerOnce(res, repeatedRequest(server, userID, path, id), func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(status)
			fmt.Fprintf(w, "answer %d", calls)
		})
		return fmt.Sprintf("%d %s", res.Code, res.Body.String())
	}
	for _, step := range []struct {
		name   string
		status int
		userID int64
		path   string
		id     string
		want   string
	}{
		{"first", 200, 1, "/api/messages/bulk-read", "a", "200 answer 1"},
		{"repeated", 200, 1, "/api/messages/bulk-read", "a", "200 answer 1"},
		{"another decision", 200, 1, "/api/messages/bulk-read", "b", "200 answer 2"},
		{"another route", 200, 1, "/api/messages/bulk-move", "a", "200 answer 3"},
		{"another user", 200, 2, "/api/messages/bulk-read", "a", "200 answer 4"},
		{"unnamed", 200, 1, "/api/messages/bulk-read", "", "200 answer 5"},
		{"unnamed again", 200, 1, "/api/messages/bulk-read", "", "200 answer 6"},
		{"refused", 503, 1, "/api/messages/bulk-read", "c", "503 answer 7"},
		{"asked again after a refusal", 200, 1, "/api/messages/bulk-read", "c", "200 answer 8"},
	} {
		status = step.status
		if got := ask(step.userID, step.path, step.id); got != step.want {
			t.Fatalf("%s: got %q, want %q", step.name, got, step.want)
		}
	}
}

func TestAnswerOnceWaitsForTheRequestStillWorking(t *testing.T) {
	server := &Server{masterKey: []byte("0123456789abcdef0123456789abcdef")}
	started, finish := make(chan struct{}), make(chan struct{})
	calls := 0
	handler := func(w http.ResponseWriter, r *http.Request) {
		calls++
		close(started)
		<-finish
		_, _ = w.Write([]byte("done"))
	}
	var wait sync.WaitGroup
	answers := make([]*httptest.ResponseRecorder, 3)
	run := func(i int) {
		answers[i] = httptest.NewRecorder()
		wait.Add(1)
		go func() {
			defer wait.Done()
			server.answerOnce(answers[i], repeatedRequest(server, 1, "/x", "a"), handler)
		}()
	}
	run(0)
	<-started
	run(1)
	run(2)
	time.Sleep(20 * time.Millisecond)
	close(finish)
	wait.Wait()
	for i, answer := range answers {
		if answer.Body.String() != "done" {
			t.Fatalf("request %d was answered %q", i, answer.Body.String())
		}
	}
	if calls != 1 {
		t.Fatalf("carried out %d times", calls)
	}
}

func TestAnswerOnceKeepsABoundedNumberOfAnswers(t *testing.T) {
	server := &Server{masterKey: []byte("0123456789abcdef0123456789abcdef")}
	for i := 0; i < repeatedRequestLimit+50; i++ {
		server.answerOnce(httptest.NewRecorder(), repeatedRequest(server, 1, "/x", fmt.Sprint(i)),
			func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	}
	if kept := len(server.repeated.users[1]); kept != repeatedRequestLimit {
		t.Fatalf("kept %d answers, want %d", kept, repeatedRequestLimit)
	}
}

// TestRepeatIsReadToItsEndBeforeItIsAnswered holds the answer back until the
// whole upload is in: a browser whose connection closes in the middle of one
// reports a failed request and never sees what was answered.
func TestRepeatIsReadToItsEndBeforeItIsAnswered(t *testing.T) {
	server := &Server{masterKey: []byte("0123456789abcdef0123456789abcdef")}
	calls := 0
	ask := func(upload io.Reader) string {
		req := repeatedRequest(server, 1, "/api/compose", "a")
		req.Body = io.NopCloser(upload)
		res := httptest.NewRecorder()
		server.answerOnce(res, req, func(w http.ResponseWriter, r *http.Request) {
			calls++
			_, _ = io.Copy(io.Discard, r.Body)
			fmt.Fprint(w, "sent")
		})
		return res.Body.String()
	}
	ask(strings.NewReader("message"))
	repeat := strings.NewReader(strings.Repeat("attachment", 1<<19))
	if got := ask(repeat); got != "sent" || calls != 1 {
		t.Fatalf("repeat answered %q after %d sends", got, calls)
	}
	if repeat.Len() != 0 {
		t.Fatalf("%d bytes of the repeat were left unread", repeat.Len())
	}
}
