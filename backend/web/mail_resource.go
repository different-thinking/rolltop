// File overview: Response rules for bytes that somebody else sent.

package web

import (
	"errors"
	"mime"
	"net/http"
	"strings"
)

// mailResourceCSP is the policy on every response whose bytes came out of a
// mail or from a server a mail named. Such a response shares the app's origin,
// so opened on its own it would be an app page with a stranger's content. The
// sandbox gives it an origin of its own with no scripts, and the rest leaves it
// only what a picture needs to draw itself. An <img> showing it is unaffected.
const mailResourceCSP = "default-src 'none'; img-src data:; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; sandbox"

// setMailResourceHeaders replaces the app's own policy for one response and
// names the content type it may carry. Call it instead of setting Content-Type.
func setMailResourceHeaders(w http.ResponseWriter, declaredType string) {
	w.Header().Set("Content-Security-Policy", mailResourceCSP)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", mailResourceContentType(declaredType))
}

// mailResourceTypes are the application/* and text/* types served under their
// own name, because a phone picks the app that opens a download by them.
var mailResourceTypes = map[string]bool{
	"application/pdf": true, "application/zip": true, "application/gzip": true,
	"application/x-7z-compressed": true, "application/vnd.rar": true,
	"application/msword": true, "application/rtf": true, "application/json": true,
	"application/pgp-encrypted": true, "application/pgp-signature": true,
	"application/pgp-keys": true, "application/pkcs7-mime": true,
	"application/pkcs7-signature": true, "application/epub+zip": true,
	"application/vnd.ms-excel": true, "application/vnd.ms-powerpoint": true,
	"application/vnd.ms-outlook": true, "application/vnd.apple.pkpass": true,
	"text/plain": true, "text/csv": true, "text/calendar": true,
	"text/vcard": true, "text/x-vcard": true, "text/markdown": true,
	"message/rfc822": true,
}

// mailResourceContentType maps the type a sender declared onto one Rolltop is
// willing to say. The sender chooses the header freely, and the browser decides
// by it what the bytes are allowed to do, so anything that is not on the list -
// scripts, HTML, XML, a value that is not one media type at all - is announced
// as bytes to save.
func mailResourceContentType(declared string) string {
	const opaque = "application/octet-stream"
	mediaType, params, err := mime.ParseMediaType(strings.TrimSpace(declared))
	if err != nil && !errors.Is(err, mime.ErrInvalidMediaParameter) {
		return opaque
	}
	mediaType = strings.ToLower(mediaType)
	kind, _, found := strings.Cut(mediaType, "/")
	if !found {
		return opaque
	}
	switch {
	case kind == "image" || kind == "audio" || kind == "video":
		return mediaType
	case strings.HasPrefix(mediaType, "application/vnd.openxmlformats-officedocument.") && !strings.HasSuffix(mediaType, "+xml"),
		strings.HasPrefix(mediaType, "application/vnd.oasis.opendocument."):
		return mediaType
	case mailResourceTypes[mediaType]:
		if charset := params["charset"]; kind == "text" && charset != "" {
			if formatted := mime.FormatMediaType(mediaType, map[string]string{"charset": charset}); formatted != "" {
				return formatted
			}
		}
		return mediaType
	}
	return opaque
}
