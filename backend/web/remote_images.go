// File overview: Remote email image cache integration for message rendering.

package web

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"rolltop/backend/plugins"
	"rolltop/backend/remoteimages"
	"rolltop/backend/store"
)

// heldBackImage stands in for a picture that has no route: it loads nothing.
const heldBackImage = "data:,held-back"

// routeRemoteImages points the remote pictures of a body the reader allowed them
// for at Rolltop's own image route and takes out the ones a rule blocks. One that
// got no route, because the message names more of them than are remembered, is
// held back rather than left at the sender's address, which the reader's browser
// would then ask for it. ok is false for a body whose pictures cannot be told
// for certain; it is shown without them.
func (s *Server) routeRemoteImages(ctx context.Context, userID int64, bodyHTML string, blockRules []string) (routed string, ok bool) {
	urls := s.remoteImageURLs(ctx, userID, bodyHTML, blockRules)
	blockers := compileRemoteImageBlockPatterns(blockRules)
	routed, err := remoteimages.Replace(bodyHTML, func(address string) (string, bool) {
		if route := urls[remoteimages.Hash(address)]; route != "" {
			return route, true
		}
		if remoteImageURLBlocked(blockers, address) {
			return "", true
		}
		return heldBackImage, true
	})
	if err != nil {
		return bodyHTML, false
	}
	return routed, true
}

// remoteImageURLs maps the remote images of a body onto Rolltop's own image
// route. Nothing is fetched here: rendering a message is not looking at it, and
// a thread is rendered for the offline copy and the prefetched neighbour too.
// The route fetches a picture when the browser asks for it, which also keeps
// the reader's own address and browser out of the sender's log.
//
// A blocked image is deliberately left out of the map: the block rules are
// written against the URL the sender wrote, so an image rewritten to
// /remote-images/<hash> would survive every rule - among them a rule added
// after the image was cached, which would then never match again for as long as
// the cache entry lives.
func (s *Server) remoteImageURLs(ctx context.Context, userID int64, bodyHTML string, blockRules []string) map[string]string {
	if s == nil || s.store == nil || s.blobs == nil || strings.TrimSpace(bodyHTML) == "" {
		return nil
	}
	candidates, err := remoteimages.Extract(bodyHTML)
	if err != nil || len(candidates) == 0 {
		return nil
	}
	blockers := compileRemoteImageBlockPatterns(blockRules)
	out := map[string]string{}
	for _, candidate := range candidates {
		if remoteImageURLBlocked(blockers, candidate.URL) {
			continue
		}
		hash := remoteimages.Hash(candidate.URL)
		if _, err := s.store.GetRemoteImageCacheByHash(ctx, userID, hash); err != nil {
			if store.IsNotFound(err) {
				err = s.store.RememberRemoteImage(ctx, userID, hash, candidate.URL)
			}
			// The picture is then missing until the mail is opened again. Left
			// at the sender's address, the browser would ask the sender for it.
			if err != nil {
				log.Printf("remote image not remembered user=%d err=%v", userID, err)
			}
		}
		out[hash] = remoteimages.CachedURL(hash)
	}
	return out
}

func (s *Server) remoteImageCache() remoteimages.Cache {
	return remoteimages.Cache{
		Store: s.store,
		Blobs: s.blobs,
		Allow: func(ctx context.Context, req plugins.RemoteImageFetchRequest) (plugins.RemoteImageFetchDecision, error) {
			return s.allowRemoteImageFetch(ctx, req)
		},
	}
}

func (s *Server) allowRemoteImageFetch(ctx context.Context, req plugins.RemoteImageFetchRequest) (plugins.RemoteImageFetchDecision, error) {
	if s == nil || s.store == nil || !s.pluginEnabled(ctx, plugins.RemoteImageBlocklist) {
		return plugins.RemoteImageFetchDecision{Allow: true}, nil
	}
	hook, ok := remoteImageBlocklistHook()
	if !ok {
		return plugins.RemoteImageFetchDecision{Allow: true}, nil
	}
	return hook.AllowRemoteImageFetch(ctx, s.store.DB(), req)
}

func (s *Server) handleRemoteImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	hash := strings.Trim(strings.TrimPrefix(r.URL.Path, remoteimages.CachedURLPrefix), "/")
	if hash == "" {
		http.NotFound(w, r)
		return
	}
	cache, err := s.store.GetRemoteImageCacheByHash(r.Context(), cu.User.ID, hash)
	if err != nil {
		// The lookup error has to be classified before the cache fields are
		// read: on a store failure the zero-valued cache also fails the checks
		// below, which turned every such failure into a silent 404.
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	var file *os.File
	if cache.Status == store.RemoteImageStatusOK {
		file, err = s.blobs.OpenUserBlob(cu.User.ID, cache.BlobPath)
		if errors.Is(err, fs.ErrNotExist) {
			// The row outlived its file, as it does when the database is
			// restored without the data volume. Nothing else would ever fetch
			// the picture again.
			if err := s.store.ForgetRemoteImageFile(r.Context(), cu.User.ID, hash); err != nil {
				s.serverError(w, r, err)
				return
			}
			cache.Status = store.RemoteImageStatusPending
		}
	}
	if cache.Status != store.RemoteImageStatusOK && !store.RemoteImageCacheFresh(cache, time.Now().Unix()) {
		cache, err = s.remoteImageCache().Load(r.Context(), plugins.RemoteImageFetchRequest{UserID: cu.User.ID, URL: cache.URL})
		if err != nil {
			if r.Context().Err() == nil {
				s.serverError(w, r, err)
			}
			return
		}
	}
	// A picture the server could not get - too large, or a host that answers
	// browsers only - is left to the browser. Only for a picture: followed as a
	// link, this would send a reader from Rolltop's address to wherever a mail
	// pointed.
	if cache.Status == store.RemoteImageStatusError && asksForImage(r) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, cache.URL, http.StatusFound)
		return
	}
	if cache.Status != store.RemoteImageStatusOK {
		http.NotFound(w, r)
		return
	}
	if file == nil {
		file, err = s.blobs.OpenUserBlob(cu.User.ID, cache.BlobPath)
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	setMailResourceHeaders(w, cache.ContentType)
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("Vary", "Cookie")
	http.ServeContent(w, r, hash, cache.FetchedAt, file)
}

// asksForImage reports whether the browser wants this address for a picture. It
// says so in Sec-Fetch-Dest, except over plain http and in browsers that do not
// know the header; there the Accept line of a picture tells it from that of a
// page.
func asksForImage(r *http.Request) bool {
	if dest := r.Header.Get("Sec-Fetch-Dest"); dest != "" {
		return dest == "image"
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	return strings.HasPrefix(accept, "image/") && !strings.Contains(accept, "text/html")
}
