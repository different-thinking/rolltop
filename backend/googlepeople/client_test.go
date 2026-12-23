// File overview: How the People client classifies Google's failures. The one
// that matters is FAILED_PRECONDITION: Google returns it for a stale sync token
// and for a stale etag with nothing in the status to tell them apart, so each
// entry point has to decide which one it asked for.

package googlepeople

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func clientAgainst(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := NewClient()
	client.BaseURL = server.URL
	client.RetryDelay = func(int) time.Duration { return time.Millisecond }
	return client
}

// A read's only precondition is the sync token. Reporting it as anything else
// would strand the connection on a cursor it can never use again.
func TestListConnectionsReportsAPreconditionAsAnExpiredSyncToken(t *testing.T) {
	client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		writeGoogleError(w, http.StatusBadRequest, "FAILED_PRECONDITION")
	})
	_, err := client.ListConnections(context.Background(), "token", ConnectionsRequest{SyncToken: "stale"})
	if !errors.Is(err, ErrSyncTokenExpired) {
		t.Fatalf("error = %v, want ErrSyncTokenExpired", err)
	}
}

// A write's only precondition is the etag, and mistaking it for an expired
// cursor would send the caller off to resync instead of resolving the conflict.
func TestUpdateContactReportsAPreconditionAsAConflict(t *testing.T) {
	client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		writeGoogleError(w, http.StatusBadRequest, "FAILED_PRECONDITION")
	})
	_, err := client.UpdateContact(context.Background(), "token",
		Person{ResourceName: "people/c1", ETag: "etag-stale"})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("error = %v, want ErrConflict", err)
	}
}

// An update without an etag would overwrite whatever Google currently holds.
// Google rejects it, but catching it here keeps a bug from ever reaching a real
// address book.
func TestUpdateContactRefusesToWriteWithoutAnETag(t *testing.T) {
	client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("an update without an etag reached Google")
	})
	if _, err := client.UpdateContact(context.Background(), "token", Person{ResourceName: "people/c1"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("error = %v, want the write refused", err)
	}
}

// Rate limits and server faults are worth another attempt; a rejected token is
// not, and retrying it four times would quadruple every failing sync.
func TestRateLimitsAreRetriedAndRejectedTokensAreNot(t *testing.T) {
	attempts := 0
	client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if attempts == 1 {
			writeGoogleError(w, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED")
			return
		}
		_ = json.NewEncoder(w).Encode(ConnectionsPage{NextSyncToken: "token-1"})
	})
	page, err := client.ListConnections(context.Background(), "token", ConnectionsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextSyncToken != "token-1" || attempts != 2 {
		t.Fatalf("attempts = %d, page = %+v, want one retry after the rate limit", attempts, page)
	}

	attempts = 0
	unauthorized := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		attempts++
		writeGoogleError(w, http.StatusUnauthorized, "UNAUTHENTICATED")
	})
	if _, err := unauthorized.ListConnections(context.Background(), "token", ConnectionsRequest{}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want the rejected token tried once", attempts)
	}
}

// A person Google no longer has is the end state a delete is asking for.
func TestDeleteContactTreatsAMissingPersonAsDone(t *testing.T) {
	client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		writeGoogleError(w, http.StatusNotFound, "NOT_FOUND")
	})
	if err := client.DeleteContact(context.Background(), "token", "people/c1"); err != nil {
		t.Fatalf("error = %v, want a missing person treated as deleted", err)
	}
}

// A photo past the limit has to be refused, not cut off. Storing the first two
// megabytes of a larger image gives the contact a corrupt icon that looks like
// a successful import.
func TestFetchPhotoRejectsAnOversizedImageInsteadOfTruncatingIt(t *testing.T) {
	// Photos are only fetched over https, so the fake host has to serve TLS.
	photoHost := func(size int) *Client {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(make([]byte, size))
		}))
		t.Cleanup(server.Close)
		client := NewClient()
		client.HTTPClient = server.Client()
		client.BaseURL = server.URL
		// The fixture is served from localhost, which production must never
		// fetch from; the size behaviour under test is independent of the host.
		client.PhotoHostAllowed = func(string) bool { return true }
		return client
	}
	oversized := photoHost(maxPhotoBytes + 64)
	if _, err := oversized.FetchPhoto(context.Background(), oversized.BaseURL+"/photo.jpg"); err == nil {
		t.Fatal("an oversized photo was accepted")
	}
	within := photoHost(1024)
	data, err := within.FetchPhoto(context.Background(), within.BaseURL+"/photo.jpg")
	if err != nil || len(data) != 1024 {
		t.Fatalf("photo of 1024 bytes = %d bytes, err = %v", len(data), err)
	}
}

// A photo URL arrives inside an API response, so it is not attacker-supplied
// today. Pinning scheme and host anyway means this server cannot be made to
// issue a request to an arbitrary address even if that ever changes.
func TestFetchPhotoOnlyFetchesFromGoogleOverHTTPS(t *testing.T) {
	client := NewClient()
	for _, target := range []string{
		"http://lh3.googleusercontent.com/photo.jpg",
		"https://evil.example.test/photo.jpg",
		"https://notgoogleusercontent.com/photo.jpg",
		"https://127.0.0.1:9000/photo.jpg",
		"not a url",
	} {
		if _, err := client.FetchPhoto(context.Background(), target); err == nil {
			t.Fatalf("photo URL %q was accepted", target)
		}
	}
	// The shard subdomain varies, so the check has to be on the suffix.
	for _, host := range []string{"lh3.googleusercontent.com", "googleusercontent.com", "LH5.GoogleUserContent.com"} {
		if !isGooglePhotoHost(host) {
			t.Fatalf("host %q was rejected, want it allowed", host)
		}
	}
}

// A create that failed may still have landed; sending it again adds the person
// twice.
func TestCreateContactIsNotSentTwice(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter){
		"lost connection": func(w http.ResponseWriter) {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
		},
		"server error": func(w http.ResponseWriter) { writeGoogleError(w, http.StatusInternalServerError, "INTERNAL") },
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			client := clientAgainst(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				fail(w)
			})
			if _, err := client.CreateContact(context.Background(), "token", Person{}); !errors.Is(err, ErrUpstream) {
				t.Fatalf("error = %v, want ErrUpstream", err)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("sent %d times, want once", got)
			}
		})
	}
}

// The host check has to hold for where a redirect leads as well.
func TestFetchPhotoRefusesARedirectToAnotherHost(t *testing.T) {
	var reached atomic.Bool
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached.Store(true) }))
	defer other.Close()
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/photo.jpg", http.StatusFound)
	}))
	defer first.Close()
	client := NewClient()
	client.HTTPClient = first.Client()
	client.PhotoHostAllowed = func(host string) bool { return "https://"+host == first.URL }
	if _, err := client.FetchPhoto(context.Background(), first.URL+"/photo.jpg"); err == nil {
		t.Fatal("the redirect was followed")
	}
	if reached.Load() {
		t.Fatal("the other host was asked")
	}
}
