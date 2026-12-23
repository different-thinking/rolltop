// File overview: Tests for what the Calendar client sends again after a failure.

package googlecalendar

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A create that failed may still have landed, and Google mailed its guests. A
// second one is a second event and a second round of invitations, so only an
// answer that says the first was not processed is worth another attempt.
func TestCreateEventIsNotSentTwice(t *testing.T) {
	drop := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}
	cases := map[string]struct {
		fail func(http.ResponseWriter)
		want int32
	}{
		"lost connection": {drop, 1},
		"server error":    {func(w http.ResponseWriter) { writeCalendarError(w, http.StatusInternalServerError, "backendError") }, 1},
		"rate limit":      {func(w http.ResponseWriter) { writeCalendarError(w, http.StatusTooManyRequests, "rateLimitExceeded") }, 2},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					test.fail(w)
					return
				}
				_ = json.NewEncoder(w).Encode(Event{ID: "e1"})
			}))
			defer server.Close()
			client := NewClient()
			client.BaseURL = server.URL
			client.RetryDelay = func(int) time.Duration { return time.Millisecond }
			_, err := client.CreateEvent(context.Background(), "token", "someone@example.test", EventWrite{Summary: "x"}, true)
			if got := calls.Load(); got != test.want {
				t.Fatalf("sent %d times, want %d (err = %v)", got, test.want, err)
			}
			if test.want == 1 && !errors.Is(err, ErrUpstream) {
				t.Fatalf("error = %v, want ErrUpstream", err)
			}
			if err != nil && strings.Contains(err.Error(), "someone@example.test") {
				t.Fatalf("error names the calendar: %v", err)
			}

			// A read is repeated after any of them.
			calls.Store(0)
			if _, err := client.GetEvent(context.Background(), "token", "primary", "e1"); err != nil || calls.Load() != 2 {
				t.Fatalf("read sent %d times, err = %v", calls.Load(), err)
			}
		})
	}
}

// Google answers a delete of an event that is gone with 410, the status of an
// expired cursor. The reader wanted it gone.
func TestDeleteOfAnEventAlreadyGoneSucceeds(t *testing.T) {
	reason := "deleted"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeCalendarError(w, http.StatusGone, reason)
	}))
	defer server.Close()
	client := NewClient()
	client.BaseURL = server.URL
	if err := client.DeleteEvent(context.Background(), "token", "primary", "e1", "etag", false); err != nil {
		t.Fatalf("delete = %v", err)
	}
	reason = "fullSyncRequired"
	if _, err := client.ListEvents(context.Background(), "token", EventsRequest{CalendarID: "primary", SyncToken: "old"}); !errors.Is(err, ErrSyncTokenExpired) {
		t.Fatalf("list = %v, want ErrSyncTokenExpired", err)
	}
}
