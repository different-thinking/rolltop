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
		`<link x="a rel=stylesheet >" rel=preconnect href=https://hint.example.test/>`,
		`<link x="a rel=stylesheet >" = rel=preconnect href=https://hint.example.test/>`,
		`<<base href=https://b.example.test/>link rel=preconnect href=https://hint.example.test/>`,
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
			`<a = href=/settings>x</a><b ="><a href=/settings>x</a><i ">`+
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

// What is taken out late must not let the text around it become a tag that the
// passes before it would have removed.
func TestEmailDocumentAssemblesNoTagFromWhatItRemoves(t *testing.T) {
	rules := []string{`blocked\.example\.test`}
	for _, body := range []string{
		`<<base href=https://b.example.test/>meta http-equiv=refresh content="0;url=https://x.example.test/">`,
		`<<link rel=stylesheet href=https://blocked.example.test/a.css>link rel=preconnect href=https://x.example.test/>`,
		`<<img src=https://blocked.example.test/p.png>link rel=preconnect href=https://x.example.test/>`,
	} {
		for _, remote := range []bool{false, true} {
			doc := emailDocumentWithInlineAttachments(body, "", remote, rules, nil)
			doc = doc[strings.Index(doc, "<body>"):]
			if strings.Contains(doc, "<meta") || strings.Contains(doc, "<link") {
				t.Errorf("remote=%v %s: %s", remote, body, doc)
			}
		}
	}
}

func TestBlockRulesReachEveryPicture(t *testing.T) {
	rules := []string{`blocked\.example\.test/p\.png\?a=1&b=2`}
	const tracker = `https://blocked.example.test/p.png?a=1&amp;b=2`
	for _, body := range []string{
		`<img alt="a > b" src="` + tracker + `">`,
		`<img srcset="https://ok.example.test/x.png 1x, ` + tracker + ` 2x">`,
		`<p style="background:url(` + tracker + `)">x</p>`,
		`<table background="` + tracker + `"></table>`,
		`<style>p{background:url(https://blocked.example.test/p.png?a=1&b=2)}</style>`,
		`<img src="https://blocked.example.test\p.png?a=1&amp;b=2">`,
		"<img src=\"https://blocked.exam\tple.test/p.png?a=1&amp;b=2\">",
	} {
		doc := emailDocumentWithInlineAttachments(body, "", true, rules, nil)
		doc = strings.ReplaceAll(doc, `data-rolltop-blocked-background="`+tracker, "")
		if strings.Contains(doc, "blocked.example.test") {
			t.Errorf("%s: %s", body, doc[strings.Index(doc, "<body>"):])
		}
	}
	kept := emailDocumentWithInlineAttachments(`<img src="/remote-images/blocked"><img src="https://ok.example.test/x.png">`, "", true, []string{"remote-images"}, nil)
	if !strings.Contains(kept, `src="/remote-images/blocked"`) || !strings.Contains(kept, "ok.example.test") {
		t.Errorf("a picture no rule names was removed: %s", kept)
	}
}

func TestAnAddressOnlyTheBrowserReadsLoadsNothing(t *testing.T) {
	doc := emailDocumentWithInlineAttachments(`<img src="https://img.example.test/a%zz.png"><p style="background:url(https://img.example.test/a%zz.png)">x</p>`, "", true, nil, nil)
	if strings.Contains(doc, ` src="https`) || strings.Contains(doc, "url(") {
		t.Errorf("loaded past the image route: %s", doc[strings.Index(doc, "<body>"):])
	}
}

func TestBackslashAddressesAreRemote(t *testing.T) {
	for _, address := range []string{`https:\\img.example.test\p.png`, `\\img.example.test\p.png`, `https://img.example.test\p.png`} {
		body := `<img src="` + address + `"><p style="background:url('` + address + `')">x</p>`
		doc := emailDocumentWithInlineAttachments(body, "", false, nil, nil)
		doc = doc[strings.Index(doc, "<body>"):]
		if !strings.Contains(doc, "data-rolltop-blocked-src=") || strings.Contains(doc, "url(") || !hasRemoteImages(body) {
			t.Errorf("%s: %s", address, doc)
		}
	}
}

func TestBlockedPicturesAreAlwaysOffered(t *testing.T) {
	for body, want := range map[string]bool{
		`<img src="https://img.example.test/p.png">`:                             true,
		`<img src="//img.example.test/p.png">`:                                   true,
		`<img srcset="https://img.example.test/p.png 1x">`:                       true,
		`<table background="https://img.example.test/p.png">`:                    true,
		`<p style="background:url(https://img.example.test/p.png)">`:             true,
		`<base href="https://img.example.test/"><img src="p.png">`:               true,
		`<img src="cid:logo"><a href="https://example.test/">x</a>`:              false,
		`<style>@font-face{src:url(https://img.example.test/f.woff2)}</style>`:   false,
		`<!--[if mso]><img src="https://img.example.test/p.png"><![endif]--><p>`: false,
	} {
		if got := hasRemoteImages(body); got != want {
			t.Errorf("hasRemoteImages(%s) = %v", body, got)
		}
	}
	// A long thread nests deeper than anything reads, and its newest message is
	// still shown on its own.
	quoted := strings.Repeat("<blockquote>", 600)
	if !hasRemoteImages(`<img src="https://img.example.test/p.png">` + quoted) {
		t.Error("the picture of a long thread is not offered")
	}
	for _, css := range []string{`url(https:\2f\2f img.example.test/p.png)`, `url(https:\00002F\/img.example.test/p.png)`,
		`url(https:\2f \2f img.example.test/p.png)`, "url(https:\\2f\r\n\\2F\timg.example.test/p.png)"} {
		if !hasRemoteImages(`<p style="background:` + css + `">x</p>` + quoted) {
			t.Errorf("%s in a long thread is not offered", css)
		}
	}
	if hasRemoteImages(`<img src="cid:logo">` + quoted) {
		t.Error("a long thread without an address offers pictures")
	}
}
