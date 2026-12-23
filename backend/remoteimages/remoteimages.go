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
	"rolltop/backend/mailparse"
	"rolltop/backend/plugins"
	"rolltop/backend/store"
)

const (
	MaxImagesPerMessage = 50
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
	imgTagRE    = regexp.MustCompile(`(?is)<img\b[^>]*>`)
	imageAttrRE = regexp.MustCompile(`(?is)\b(src|srcset)\s*=\s*("([^"]*)"|'([^']*)'|([^\s>]+))`)
	cssURLRE    = regexp.MustCompile(`(?is)url\(\s*("([^"]*)"|'([^']*)'|([^'")\s]+))\s*\)`)
	// loadSlots bounds the images held in memory at once, for all users.
	loadSlots = make(chan struct{}, 8)
)

// Extract finds remote image URLs in img src/srcset and CSS url(...) references.
func Extract(bodyHTML string) []Candidate {
	if strings.TrimSpace(bodyHTML) == "" {
		return nil
	}
	seen := map[string]bool{}
	out := []Candidate{}
	add := func(raw, source string) {
		for _, candidate := range normalizeCandidates(raw) {
			if candidate == "" || seen[candidate] {
				continue
			}
			seen[candidate] = true
			out = append(out, Candidate{URL: candidate, Source: source})
			if len(out) >= MaxImagesPerMessage {
				return
			}
		}
	}
	for _, tag := range imgTagRE.FindAllString(bodyHTML, -1) {
		for _, match := range imageAttrRE.FindAllStringSubmatch(tag, -1) {
			value := firstNonEmpty(match[3], match[4], match[5])
			if strings.EqualFold(match[1], "srcset") {
				for _, part := range strings.Split(value, ",") {
					fields := strings.Fields(strings.TrimSpace(part))
					if len(fields) > 0 {
						add(fields[0], "srcset")
					}
				}
			} else {
				add(value, "img-src")
			}
			if len(out) >= MaxImagesPerMessage {
				return out
			}
		}
	}
	for _, match := range cssURLRE.FindAllStringSubmatch(bodyHTML, -1) {
		add(firstNonEmpty(match[2], match[3], match[4]), "css-url")
		if len(out) >= MaxImagesPerMessage {
			return out
		}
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
// itself and dials only addresses privateIP lets through, so a name that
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
		if privateIP(ip.IP) {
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

// blockedIPNets are the IANA special-purpose ranges the net.IP helpers below do
// not recognise but that must still never be dialed: reaching one turns the
// remote-image proxy into an SSRF gateway to shared, reserved, or documentation
// space. Loopback, RFC1918/ULA private, link-local, multicast, and unspecified
// addresses are handled by the method checks in privateIP.
var blockedIPNets = parseCIDRs(
	// IPv4 -- IANA IPv4 Special-Purpose Address Registry
	"0.0.0.0/8",       // "this host on this network"
	"100.64.0.0/10",   // shared address space (carrier-grade NAT)
	"192.0.0.0/24",    // IETF protocol assignments
	"192.0.2.0/24",    // TEST-NET-1 (documentation)
	"192.88.99.0/24",  // 6to4 relay anycast (deprecated)
	"198.18.0.0/15",   // benchmarking
	"198.51.100.0/24", // TEST-NET-2 (documentation)
	"203.0.113.0/24",  // TEST-NET-3 (documentation)
	"240.0.0.0/4",     // reserved / future use (includes 255.255.255.255)
	// IPv6 -- IANA IPv6 Special-Purpose Address Registry
	"2002::/16",     // 6to4 (embeds an IPv4 target that could be internal)
	"64:ff9b::/96",  // NAT64 (embeds an IPv4 target that could be internal)
	"100::/64",      // discard-only
	"2001:db8::/32", // documentation
	"fec0::/10",     // deprecated site-local
)

func parseCIDRs(cidrs ...string) []*net.IPNet {
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, c := range cidrs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			panic("remoteimages: invalid blocked CIDR " + c + ": " + err.Error())
		}
		nets = append(nets, n)
	}
	return nets
}

// privateIP reports whether an address must not be fetched. An IPv4-mapped IPv6
// address is matched against the IPv4 ranges too (net.IPNet.Contains folds it to
// its v4 form), so encoding a private v4 as ::ffff:a.b.c.d does not slip past.
func privateIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
		ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	for _, n := range blockedIPNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func validRemoteImageURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

func normalizeCandidates(raw string) []string {
	raw = strings.TrimSpace(html.UnescapeString(raw))
	raw = strings.Trim(raw, `"'`)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	if !validRemoteImageURL(raw) {
		return nil
	}
	return []string{normalizeURL(raw)}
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

func ReplaceCached(bodyHTML string, cache map[string]string) string {
	if len(cache) == 0 || strings.TrimSpace(bodyHTML) == "" {
		return bodyHTML
	}
	rewrite := func(raw string) string {
		key := Hash(raw)
		if replacement := cache[key]; replacement != "" {
			return replacement
		}
		return raw
	}
	bodyHTML = imageAttrRE.ReplaceAllStringFunc(bodyHTML, func(attr string) string {
		m := imageAttrRE.FindStringSubmatch(attr)
		if len(m) == 0 {
			return attr
		}
		name := m[1]
		value := firstNonEmpty(m[3], m[4], m[5])
		quote := `"`
		if strings.Contains(attr, "'") && !strings.Contains(attr, `"`) {
			quote = `'`
		}
		if strings.EqualFold(name, "srcset") {
			parts := strings.Split(value, ",")
			for i, part := range parts {
				fields := strings.Fields(strings.TrimSpace(part))
				if len(fields) > 0 {
					fields[0] = rewrite(fields[0])
					parts[i] = strings.Join(fields, " ")
				}
			}
			return name + "=" + quote + strings.Join(parts, ", ") + quote
		}
		return name + "=" + quote + rewrite(value) + quote
	})
	return cssURLRE.ReplaceAllStringFunc(bodyHTML, func(value string) string {
		m := cssURLRE.FindStringSubmatch(value)
		if len(m) == 0 {
			return value
		}
		raw := firstNonEmpty(m[2], m[3], m[4])
		return "url(" + rewrite(raw) + ")"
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
