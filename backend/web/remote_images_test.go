// File overview: Remote images are fetched when somebody looks at them, and by
// the server where it can.

package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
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

// With pictures allowed, the reader's browser asks Rolltop for them, however
// many a message names and however it spells their address.
func TestEveryAllowedPictureStaysOffTheSendersServer(t *testing.T) {
	ctx := t.Context()
	f := newTwoFactorFixture(t)
	f.server.blobs = blob.New(t.TempDir())
	user := f.user("me@example.test", false)
	var many, commented strings.Builder
	for i := range remoteimages.MaxImagesPerMessage + 5 {
		fmt.Fprintf(&many, `<img src="https://img.example.test/%d.png" srcset="https://img.example.test/%d-2x.png 2x">`, i, i)
		fmt.Fprintf(&commented, `<!-- <img src="https://img.example.test/%d.png"> -->`, i)
	}
	for name, body := range map[string]string{
		"many":      many.String() + `<p style="background:url(https://img.example.test/last.png)">x</p>`,
		"commented": commented.String() + `<img src="https://img.example.test/seen.png">`,
		"base":      `<base href="https://img.example.test/a/"><img src="hero.png"><p style="background:url(bg.png)">x</p>`,
		"no base":   `<base href=""><base href="https://img.example.test/"><img src="hero.png"><img src="https://img.example.test/p.png">`,
		"svg base":  `<svg><base href="https://img.example.test/"></base></svg><img src="hero.png"><img src="https://img.example.test/p.png">`,
		"text base": `<textarea><base href="https://img.example.test/"></textarea><img src="hero.png"><img src="https://img.example.test/p.png">`,
	} {
		routed, ok := f.server.routeRemoteImages(ctx, user.ID, body, nil)
		doc := emailDocumentWithInlineAttachments(routed, "", ok, nil, nil)
		if strings.Contains(strings.ReplaceAll(doc, `&lt;base href=&#34;https://img.example.test/`, ""), "img.example.test") {
			t.Errorf("%s: a picture is left at the sender's address\n%.300s", name, doc[strings.Index(doc, "<body>"):])
		}
		if !strings.Contains(doc, remoteimages.CachedURLPrefix) {
			t.Errorf("%s: no picture leads to the image route", name)
		}
	}
	seen, _ := f.server.routeRemoteImages(ctx, user.ID, commented.String()+`<img src="https://img.example.test/seen.png">`, nil)
	if !strings.Contains(seen, remoteimages.CachedURL(remoteimages.Hash("https://img.example.test/seen.png"))) {
		t.Error("pictures in comments took the place of a visible one")
	}
}

// A rule holds however the sender spells the reference, and a body that cannot be
// read for certain is shown without its pictures.
func TestABlockedPictureIsTakenOutHoweverItIsWritten(t *testing.T) {
	f := newTwoFactorFixture(t)
	f.server.blobs = blob.New(t.TempDir())
	user := f.user("me@example.test", false)
	rules := []string{`img\.example\.test`}
	for _, body := range []string{
		`<img src="https://img.example.test/p.png">`,
		`<p style="background:\75rl(https://img.example.test/p.png)">x</p>`,
		`<style>p{background:image-set("https://img.example.test/p.png" 1x)}</style>`,
		`<svg><rect mask="url(https://img.example.test/p.png)"/></svg>`,
	} {
		routed, ok := f.server.routeRemoteImages(t.Context(), user.ID, body, rules)
		if !ok || strings.Contains(routed, "img.example.test") || strings.Contains(routed, remoteimages.CachedURLPrefix) {
			t.Errorf("%s\n=> %v %s", body, ok, routed)
		}
	}
	deep := strings.Repeat("<b>", 1000) + `<img src="https://img.example.test/p.png">`
	if _, ok := f.server.routeRemoteImages(t.Context(), user.ID, deep, nil); ok {
		t.Error("a body too deep to read is shown with its pictures")
	}
}

// A string in a custom property is measured from the base like any reference, so
// no spelling of one may outlast the document.
func TestNoDeclaredBaseIsLeftInTheDocument(t *testing.T) {
	for _, href := range []string{
		"https://img.example.test/", `https:\\img.example.test/`, "https:///img.example.test/", "http:img.example.test/",
		"ht\ntps://img.example.test/", "&#1;https://img.example.test/", "https://img.example.test/a%zz/", "",
	} {
		body := `<base href="` + href + `"><p style="--p:'p.png';background:image-set(var(--p) 1x)">x</p>`
		doc := emailDocumentWithInlineAttachments(body, "", true, nil, nil)
		if doc = doc[strings.Index(doc, "<body>"):]; strings.Contains(doc, "<base") {
			t.Errorf("base %q is left: %s", href, doc)
		}
	}
	got := resolveRefsAgainstDeclaredBase(`<base href="https:\\img.example.test/a/"><img src="p.png">`)
	if !strings.Contains(got, `src="https://img.example.test/a/p.png"`) {
		t.Errorf("resolved against another base than the browser's: %s", got)
	}
}
