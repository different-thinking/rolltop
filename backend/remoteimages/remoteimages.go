// File overview: Remote email image extraction and user-scoped warm cache.

package remoteimages

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"html"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"rolltop/backend/blob"
	"rolltop/backend/htmltag"
	"rolltop/backend/mailparse"
	"rolltop/backend/netguard"
	"rolltop/backend/plugins"
	"rolltop/backend/store"
)

const (
	// MaxImagesPerMessage bounds the addresses one message has remembered. None
	// of them is fetched before the browser asks for the picture.
	MaxImagesPerMessage = 200
	MaxImageBytes       = 10 * 1024 * 1024
	FetchTimeout        = 2 * time.Second
	SuccessTTL          = 30 * 24 * time.Hour
	ErrorTTL            = 15 * time.Minute
	BlockedTTL          = 24 * time.Hour
)

type Candidate struct {
	URL    string
	Source string
}

type Cache struct {
	Store *store.Store
	Blobs *blob.Store
	Allow func(context.Context, plugins.RemoteImageFetchRequest) (plugins.RemoteImageFetchDecision, error)
}

var (
	cssURLRE = regexp.MustCompile(`(?is)url\(\s*("([^"]*)"|'([^']*)'|([^'")\s]+))\s*\)`)
	// loadSlots bounds the images held in memory at once, for all users.
	loadSlots = make(chan struct{}, 8)
)

// imageAttrSource names the attributes a browser loads a picture from, and what
// a candidate found there is called; "" for every other attribute.
func imageAttrSource(element, attr string) string {
	switch attr = strings.ToLower(attr); attr {
	case "srcset", "background", "poster":
		return attr
	case "src":
		if element == "img" || element == "input" {
			return "img-src"
		}
	case "href", "xlink:href":
		if element == "image" {
			return "img-src"
		}
	}
	return ""
}

// Extract finds the remote pictures a body asks for, in its tags and in CSS
// url(...) references.
func Extract(bodyHTML string) []Candidate {
	seen := map[string]bool{}
	var out []Candidate
	add := func(raw, source string) {
		if len(out) >= MaxImagesPerMessage {
			return
		}
		address := Address(raw)
		if address == "" || seen[address] {
			return
		}
		seen[address] = true
		out = append(out, Candidate{URL: address, Source: source})
	}
	htmltag.Each(bodyHTML, func(tag string) {
		if len(out) >= MaxImagesPerMessage {
			return
		}
		element := htmltag.Name(tag)
		htmltag.EachAttr(tag, func(name, value string) {
			switch source := imageAttrSource(element, name); source {
			case "":
			case "srcset":
				for _, candidate := range htmltag.Srcset(value) {
					add(candidate.URL, source)
				}
			default:
				add(value, source)
			}
		})
	})
	for len(out) < MaxImagesPerMessage {
		at := cssURLRE.FindStringIndex(bodyHTML)
		if at == nil {
			break
		}
		match := cssURLRE.FindStringSubmatch(bodyHTML[at[0]:at[1]])
		add(firstNonEmpty(match[2], match[3], match[4]), "css-url")
		bodyHTML = bodyHTML[at[1]:]
	}
	return out
}

func Hash(rawURL string) string {
	sum := sha256.Sum256([]byte(normalizeURL(rawURL)))
	return hex.EncodeToString(sum[:])
}

// Load fetches the one image req names and stores it for the user, unless the
// cache already holds an answer that is still good. It is only ever called
// because somebody is looking at the picture: a fetch made when the mail
// arrives, or when a thread is merely rendered ahead of time, tells the sender
// that the address exists and is read, about mail nobody opened.
func (c Cache) Load(ctx context.Context, req plugins.RemoteImageFetchRequest) (store.RemoteImageCache, error) {
	if c.Store == nil || c.Blobs == nil {
		return store.RemoteImageCache{}, errors.New("remote image cache is not available")
	}
	req.URL = normalizeURL(req.URL)
	hash := Hash(req.URL)
	select {
	case loadSlots <- struct{}{}:
		defer func() { <-loadSlots }()
	case <-ctx.Done():
		return store.RemoteImageCache{}, ctx.Err()
	}
	now := time.Now().UTC()
	// Asked again behind the slot: a second view of the same mail may have
	// fetched it while this one waited.
	if existing, err := c.Store.GetRemoteImageCacheByHash(ctx, req.UserID, hash); err == nil && store.RemoteImageCacheFresh(existing, now.Unix()) {
		return existing, nil
	}
	row := store.RemoteImageCache{UserID: req.UserID, URLHash: hash, URL: req.URL}
	if c.Allow != nil {
		decision, err := c.Allow(ctx, req)
		if err != nil {
			return store.RemoteImageCache{}, err
		}
		if !decision.Allow {
			row.Status = store.RemoteImageStatusBlocked
			row.Error = firstNonEmpty(decision.Reason, "blocked")
			row.ExpiresAt = now.Add(BlockedTTL)
			return c.Store.UpsertRemoteImageCache(ctx, row)
		}
	}
	data, contentType, err := fetch(ctx, req.URL)
	if err != nil {
		// A reader who closed the message says nothing about the image.
		if ctx.Err() != nil {
			return store.RemoteImageCache{}, ctx.Err()
		}
		row.Status = store.RemoteImageStatusError
		if errors.Is(err, errPrivateHost) {
			// The browser is not sent there either: that would let a mail aim
			// requests at the network its reader sits in.
			row.Status = store.RemoteImageStatusBlocked
		}
		row.Error = mailparse.SanitizeText(err.Error())
		row.ExpiresAt = now.Add(ErrorTTL)
		return c.Store.UpsertRemoteImageCache(ctx, row)
	}
	saved, err := c.Blobs.SaveRemoteImage(req.UserID, hash, data)
	if err != nil {
		return store.RemoteImageCache{}, err
	}
	blobRec, err := c.Store.CreateBlob(ctx, store.BlobRecord{UserID: req.UserID, Kind: "remote-image", Path: saved.Path, SHA256: saved.SHA256, Size: saved.Size})
	if err != nil {
		return store.RemoteImageCache{}, err
	}
	row.BlobID = blobRec.ID
	row.BlobPath = saved.Path
	row.ContentType = contentType
	row.Size = saved.Size
	row.Status = store.RemoteImageStatusOK
	row.FetchedAt = now
	row.ExpiresAt = now.Add(SuccessTTL)
	return c.Store.UpsertRemoteImageCache(ctx, row)
}

func fetch(ctx context.Context, rawURL string) ([]byte, string, error) {
	if !validRemoteImageURL(rawURL) {
		return nil, "", errors.New("remote image address is not http or https")
	}
	ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
	defer cancel()
	client := &http.Client{
		Timeout: FetchTimeout,
		Transport: &http.Transport{
			Proxy:       nil,
			DialContext: safeDialContext,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return http.ErrUseLastResponse
			}
			if !validRemoteImageURL(req.URL.String()) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Accept", "image/*,*/*;q=0.2")
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, "", errors.New("remote image returned non-2xx")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxImageBytes+1))
	if err != nil {
		return nil, "", err
	}
	if int64(len(data)) > MaxImageBytes {
		return nil, "", errors.New("remote image is too large")
	}
	contentType := imageContentType(resp.Header.Get("Content-Type"), data)
	if contentType == "" {
		return nil, "", errors.New("remote resource is not an image")
	}
	return data, contentType, nil
}

// imageContentType returns the one image type a response is stored under, or ""
// when it is not a picture. The server names it freely and Rolltop repeats it
// later under its own origin, so a header that is not a single well-formed
// media type is not repeated; the bytes answer for it instead.
func imageContentType(header string, data []byte) string {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(header))
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		mediaType = http.DetectContentType(data)
	}
	mediaType = strings.ToLower(mediaType)
	if !strings.HasPrefix(mediaType, "image/") {
		return ""
	}
	return mediaType
}

var errPrivateHost = errors.New("remote image host resolves only to private addresses")

// SafeDialContext is the dialer behind every fetch this package makes, for a
// caller outside it that fetches a URL taken from mail. It resolves the host
// itself and dials only addresses netguard lets through, so a name that
// resolves to loopback, a private range or a special-purpose block cannot turn
// the fetch into a request against the network Rolltop runs in. It is used as
// an http.Transport's DialContext with the proxy switched off: a proxy would
// do the resolving instead and nothing here would see the address.
func SafeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return safeDialContext(ctx, network, address)
}

func safeDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var firstErr error
	dialer := &net.Dialer{Timeout: FetchTimeout}
	for _, ip := range ips {
		if netguard.Private(ip.IP) {
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.IP.String(), port))
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, errPrivateHost
}

func validRemoteImageURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// Address is the remote address a reference in a mail names, in the one spelling
// it is remembered, looked up and blocked under; "" when it names none.
func Address(raw string) string {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	raw = browserSpelling(strings.Trim(raw, `"'`))
	if !validRemoteImageURL(raw) {
		return ""
	}
	return normalizeURL(raw)
}

// lineBreaks are the characters a browser drops from an address.
var lineBreaks = strings.NewReplacer("\t", "", "\n", "", "\r", "")

// browserSpelling writes a web address the way a browser understands it, which
// is more than url.Parse reads: a backslash is a slash up to the query, and any
// number of slashes may lead to the host.
func browserSpelling(raw string) string {
	raw = lineBreaks.Replace(raw)
	path, rest := raw, ""
	if at := strings.IndexAny(raw, "?#"); at >= 0 {
		path, rest = raw[:at], raw[at:]
	}
	path = strings.ReplaceAll(path, `\`, "/")
	scheme := "https:"
	for _, known := range []string{"http:", "https:"} {
		if len(path) >= len(known) && strings.EqualFold(path[:len(known)], known) {
			scheme, path = known, path[len(known):]
			break
		}
	}
	if !strings.HasPrefix(path, "//") {
		return raw
	}
	return scheme + "//" + strings.TrimLeft(path, "/") + rest
}

func normalizeURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(html.UnescapeString(raw)))
	if err != nil {
		return strings.TrimSpace(raw)
	}
	u.Fragment = ""
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// ReplaceCached points every picture the cache answers for at its route.
func ReplaceCached(bodyHTML string, cache map[string]string) string {
	if len(cache) == 0 {
		return bodyHTML
	}
	return Replace(bodyHTML, func(address string) string { return cache[Hash(address)] })
}

// Replace puts what lookup answers in place of the address of every remote
// picture; "" leaves it as it is. It reads the body exactly as Extract does: a
// reference one of them sees and the other does not would be loaded from the
// sender.
func Replace(bodyHTML string, lookup func(address string) string) string {
	rewrite := func(raw string) (string, bool) {
		address := Address(raw)
		if address == "" {
			return raw, false
		}
		replacement := lookup(address)
		return replacement, replacement != ""
	}
	bodyHTML = htmltag.Replace(bodyHTML, func(tag string) string {
		element := htmltag.Name(tag)
		return htmltag.RewriteAttrs(tag, func(name, value, quote string) (string, bool) {
			switch imageAttrSource(element, name) {
			case "":
				return "", false
			case "srcset":
				candidates := htmltag.Srcset(value)
				changed := false
				for i := range candidates {
					if replacement, ok := rewrite(candidates[i].URL); ok {
						candidates[i].URL, changed = replacement, true
					}
				}
				return name + "=" + htmltag.Quote(htmltag.JoinSrcset(candidates), quote), changed
			default:
				replacement, ok := rewrite(value)
				return name + "=" + htmltag.Quote(replacement, quote), ok
			}
		})
	})
	return cssURLRE.ReplaceAllStringFunc(bodyHTML, func(value string) string {
		m := cssURLRE.FindStringSubmatch(value)
		replacement, ok := rewrite(firstNonEmpty(m[2], m[3], m[4]))
		if !ok {
			return value
		}
		return "url(" + replacement + ")"
	})
}

// CachedURLPrefix is the route a cached remote image is served from. It is a
// constant because the message renderer has to recognise the URLs written here
// as its own: everything else that is root-relative in a message body was
// written for the sender's web server and is dropped.
const CachedURLPrefix = "/remote-images/"

func CachedURL(hash string) string {
	return CachedURLPrefix + hash
}
