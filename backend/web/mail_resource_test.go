// File overview: Tests for the response rules on bytes somebody else sent.

package web

import (
	"net/http/httptest"
	"strings"
	"testing"

	"rolltop/backend/store"
)

func TestMailResourceContentTypeNeverNamesActiveContent(t *testing.T) {
	const opaque = "application/octet-stream"
	for declared, want := range map[string]string{
		"image/png":                    "image/png",
		"Image/JPEG; name=a.jpg":       "image/jpeg",
		"image/svg+xml":                "image/svg+xml",
		"application/pdf":              "application/pdf",
		"text/plain; charset=utf-8":    "text/plain; charset=utf-8",
		"text/calendar; method=INVITE": "text/calendar",
		"text/javascript":              opaque,
		"application/javascript":       opaque,
		"application/ecmascript":       opaque,
		"text/html":                    opaque,
		"application/xhtml+xml":        opaque,
		"text/xml":                     opaque,
		"text/css":                     opaque,
		"application/wasm":             opaque,
		"image/png, text/javascript":   opaque,
		"":                             opaque,
		"nonsense":                     opaque,
	} {
		if got := mailResourceContentType(declared); got != want {
			t.Errorf("mailResourceContentType(%q) = %q, want %q", declared, got, want)
		}
	}
}

func TestMailResourceHeadersReplaceTheAppPolicy(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Security-Policy", "script-src 'self'")
	setMailResourceHeaders(rec, "image/svg+xml")
	policy := rec.Header().Get("Content-Security-Policy")
	if strings.Contains(policy, "'self'") || !strings.Contains(policy, "default-src 'none'") {
		t.Fatalf("policy = %q", policy)
	}
	if !strings.HasSuffix(policy, "; sandbox") {
		t.Fatalf("policy must sandbox without any allowance: %q", policy)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("nosniff missing")
	}
}

func TestEmailDocumentLinksNeverLeadIntoTheApp(t *testing.T) {
	attachments := []store.Attachment{{ID: 7, ContentID: "part", ContentType: "image/svg+xml"}}
	doc := emailDocumentWithInlineAttachments(
		`<a href="cid:part">one</a><a href="/remote-images/abc">two</a><a href=/attachments/7/inline>three</a>`+
			`<a href="settings">four</a><map><area href="CID:part"></map><a href="&#x2f;mail">five</a>`+
			`<img src="cid:part"><a href="https://example.test/x">out</a><a href="mailto:a@example.test">mail</a><a href="#top">top</a>`,
		"", false, nil, attachments)
	for _, bad := range []string{` href="/`, ` href=/`, ` href="settings`, ` href="cid:`, ` href="CID:`, ` href="&#x2f;`} {
		if strings.Contains(doc, bad) {
			t.Errorf("document still links into the app (%s): %s", bad, doc)
		}
	}
	for _, want := range []string{`src="/attachments/7/inline"`, ` href="https://example.test/x"`, ` href="mailto:a@example.test"`, ` href="#top"`} {
		if !strings.Contains(doc, want) {
			t.Errorf("document lost %s: %s", want, doc)
		}
	}
}

func TestEmailDocumentKeepsLinksResolvedByTheMessagesOwnBase(t *testing.T) {
	doc := emailDocument(`<base href="https://shop.example.test/"><a href="deal">deal</a>`, "", false)
	if !strings.Contains(doc, `href="https://shop.example.test/deal"`) {
		t.Fatalf("resolved link was dropped: %s", doc)
	}
}

func TestEmailDocumentKeepsNoConnectionHints(t *testing.T) {
	for _, body := range []string{
		`<link rel="preconnect" href="https://hint.example.test/">`,
		`<link rel="preconnect" href="https:&#47;&#47;hint.example.test/">`,
		`<link b"c rel=dns-prefetch href=//hint.example.test>`,
		`<link rel="stylesheet preconnect" href="https://hint.example.test/">`,
		`<li<link>nk rel=preconnect href=https://hint.example.test/>`,
		`<p>cut off</p><link rel=preconnect href="https://hint.example.test/"`,
	} {
		for _, remote := range []bool{false, true} {
			doc := strings.ToLower(emailDocumentWithInlineAttachments(body, "", remote, nil, nil))
			if strings.Contains(doc, "<link") {
				t.Errorf("remote=%v %s: %s", remote, body, doc[strings.Index(doc, "<body>"):])
			}
		}
	}
	kept := emailDocumentWithInlineAttachments(`<link rel="StyleSheet" href="https://cdn.example.test/a.css">`, "", true, nil, nil)
	if !strings.Contains(kept, "https://cdn.example.test/a.css") {
		t.Error("an allowed stylesheet was dropped")
	}
}

func TestEmailDocumentReadsTagsWithStrayQuotes(t *testing.T) {
	doc := emailDocumentWithInlineAttachments(
		`<a b"c href=/settings>x</a><img b'c src=https://img.example.test/p.png><img src="https:&#47;&#47;img.example.test/q.png">`+
			`<a title="a > b" href="https://ok.example.test/">y</a>`, "", false, nil, nil)
	for _, live := range []string{` href=/settings`, ` src=https`, ` src="https`} {
		if strings.Contains(doc, live) {
			t.Errorf("%q is still live: %s", live, doc[strings.Index(doc, "<body>"):])
		}
	}
	if !strings.Contains(doc, `<a title="a > b" href="https://ok.example.test/">`) {
		t.Error("an ordinary link was changed")
	}
}
