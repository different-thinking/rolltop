// File overview: Remote images are fetched when somebody looks at them, and by
// the server where it can.

package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"rolltop/backend/blob"
	"rolltop/backend/remoteimages"
	"rolltop/backend/store"
)

func TestRemoteImagesAreOnlyFetchedWhenTheBrowserAsks(t *testing.T) {
	f := newTwoFactorFixture(t)
	f.server.blobs = blob.New(t.TempDir())
	ctx := context.Background()
	user, other := f.user("me@example.test", false), f.user("other@example.test", false)
	var hits atomic.Int64
	sender := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer sender.Close()

	const address = "http://picture.invalid/pixel.png"
	hash := remoteimages.Hash(address)
	urls := f.server.remoteImageURLs(ctx, user.ID, `<img src="`+address+`">`, nil)
	if urls[hash] != remoteimages.CachedURL(hash) {
		t.Fatalf("urls = %v", urls)
	}
	row, err := f.db.GetRemoteImageCacheByHash(ctx, user.ID, hash)
	if err != nil || row.Status != store.RemoteImageStatusPending || row.URL != address {
		t.Fatalf("rendering left %+v, %v", row, err)
	}

	get := func(email, dest string) *httptest.ResponseRecorder {
		b := f.browser()
		b.login(email)
		req := httptest.NewRequest("GET", urls[hash], nil)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: b.cookies[sessionCookie]})
		req.Header.Set("Sec-Fetch-Dest", dest)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		return rec
	}
	if rec := get(other.Email, "image"); rec.Code != http.StatusNotFound {
		t.Fatalf("another user's image answered %d", rec.Code)
	}
	// A name that does not resolve is an image the server cannot get.
	if rec := get(user.Email, "image"); rec.Code != http.StatusFound || rec.Header().Get("Location") != address {
		t.Fatalf("an image the server cannot get answered %d", rec.Code)
	}
	if rec := get(user.Email, "document"); rec.Code != http.StatusNotFound {
		t.Fatalf("followed as a link it answered %d", rec.Code)
	}
	if row, _ := f.db.GetRemoteImageCacheByHash(ctx, user.ID, hash); row.Status != store.RemoteImageStatusError {
		t.Fatalf("status = %s", row.Status)
	}
	// Rendering again leaves what is known about the image alone.
	f.server.remoteImageURLs(ctx, user.ID, `<img src="`+address+`">`, nil)
	if row, _ := f.db.GetRemoteImageCacheByHash(ctx, user.ID, hash); row.Status != store.RemoteImageStatusError {
		t.Fatalf("rendering reset the status to %s", row.Status)
	}

	// A row that outlived its file is fetched again, which here ends like every
	// other fetch: at the sender's address.
	row.Status, row.BlobPath = store.RemoteImageStatusOK, fmt.Sprintf("users/%d/blobs/remote-images/gone", user.ID)
	if _, err := f.db.UpsertRemoteImageCache(ctx, row); err != nil {
		t.Fatal(err)
	}
	if rec := get(user.Email, "image"); rec.Code != http.StatusFound {
		t.Fatalf("an image whose file is gone answered %d", rec.Code)
	}

	// An address in a private network - loopback here - is asked for neither by
	// the server nor by the reader's browser.
	inside := sender.URL + "/pixel.png"
	urls[hash] = f.server.remoteImageURLs(ctx, user.ID, `<img src="`+inside+`">`, nil)[remoteimages.Hash(inside)]
	for range 2 {
		if rec := get(user.Email, "image"); rec.Code != http.StatusNotFound || hits.Load() != 0 {
			t.Fatalf("a private address answered %d after %d requests", rec.Code, hits.Load())
		}
	}

	// Without the database the address stays Rolltop's, not the sender's.
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if got := f.server.remoteImageURLs(ctx, user.ID, `<img src="`+address+`">`, nil); got[hash] != remoteimages.CachedURL(hash) {
		t.Fatalf("urls without a database = %v", got)
	}
}

// Plain http and older browsers come without Sec-Fetch-Dest.
func TestAsksForImageWithoutFetchMetadata(t *testing.T) {
	for _, tc := range []struct {
		dest, accept string
		want         bool
	}{
		{"image", "", true},
		{"document", "image/*", false},
		{"", "image/avif,image/webp,image/png,image/svg+xml,image/*;q=0.8,*/*;q=0.5", true},
		{"", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,*/*;q=0.8", false},
		{"", "image/gif, image/jpeg, text/html", false},
		{"", "*/*", false},
		{"", "", false},
	} {
		req := httptest.NewRequest("GET", "/remote-images/x", nil)
		req.Header.Set("Sec-Fetch-Dest", tc.dest)
		req.Header.Set("Accept", tc.accept)
		if got := asksForImage(req); got != tc.want {
			t.Errorf("dest %q accept %q = %v", tc.dest, tc.accept, got)
		}
	}
}
