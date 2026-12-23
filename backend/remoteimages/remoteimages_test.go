package remoteimages

import (
	"strings"
	"testing"
)

func TestExtractFindsImageSources(t *testing.T) {
	html := `<div style="background-image:url('https://cdn.example.test/bg.png')">
		<img src="//cdn.example.test/a.png" srcset="https://cdn.example.test/b.png 1x, https://cdn.example.test/c.png 2x">
		<img src="cid:inline">
	</div>`

	got, err := Extract(html)
	if err != nil {
		t.Fatal(err)
	}
	var urls []string
	for _, item := range got {
		urls = append(urls, item.URL+" "+item.Source)
	}
	joined := strings.Join(urls, "\n")
	for _, want := range []string{
		"https://cdn.example.test/a.png img-src",
		"https://cdn.example.test/b.png srcset",
		"https://cdn.example.test/c.png srcset",
		"https://cdn.example.test/bg.png css-url",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("extracted URLs:\n%s\nmissing %s", joined, want)
		}
	}
	if strings.Contains(joined, "cid:inline") {
		t.Fatalf("cid URL should not be extracted: %s", joined)
	}
}

func TestReplaceCachedRewritesKnownRemoteImages(t *testing.T) {
	original := "https://cdn.example.test/a.png"
	html := `<img src="https://cdn.example.test/a.png"><div style="background-image:url(https://cdn.example.test/bg.png)"></div>`
	cache := map[string]string{
		Hash(original):                          "/remote-images/" + Hash(original),
		Hash("https://cdn.example.test/bg.png"): "/remote-images/bg",
	}

	got := ReplaceCached(html, cache)

	if !strings.Contains(got, `/remote-images/`+Hash(original)) {
		t.Fatalf("src was not rewritten: %s", got)
	}
	if !strings.Contains(got, `url(/remote-images/bg)`) {
		t.Fatalf("css URL was not rewritten: %s", got)
	}
}

// What one of the two sees and the other does not is loaded from the sender by
// the reader's own browser.
func TestReplaceCachedReachesEveryExtractedImage(t *testing.T) {
	for _, body := range []string{
		`<img alt="a > b" src="https://img.example.test/p.png">`,
		`<img = b"c src='//img.example.test/p.png'>`,
		`<img src="https:&#47;&#47;img.example.test/p.png?a=1&amp;b=2">`,
		`<img srcset="https://img.example.test/w_1,h_1/p.png 1x, https://img.example.test/q.png 2x">`,
		`<picture><source srcset="https://img.example.test/p.png"></picture>`,
		`<table background="https://img.example.test/p.png"><td background=https://img.example.test/q.png></table>`,
		`<p style="background:url(&quot;https://img.example.test/p.png&quot;)">x</p>`,
		`<input type="image" src="https://img.example.test/p.png">`,
		`<img src="https://img.example.test\p.png">`,
		`<img src="https:\\img.example.test\p.png">`,
		`<img src="https:///img.example.test/p.png">`,
		"<img src=\"https://img.exam\tple.test/p\n.png\">",
	} {
		cache := map[string]string{}
		found, _ := Extract(body)
		for _, candidate := range found {
			cache[Hash(candidate.URL)] = CachedURL(Hash(candidate.URL))
		}
		if len(cache) == 0 {
			t.Errorf("nothing found in %s", body)
		}
		if got := ReplaceCached(body, cache); strings.Contains(got, "img.example.test") || !strings.Contains(got, CachedURLPrefix) {
			t.Errorf("%s\n=> %s", body, got)
		}
	}
	if got, _ := Extract(`<a title='<img src="https://img.example.test/p.png">' href="https://example.test/">x</a><script src="https://example.test/x.js"></script>`); len(got) != 0 {
		t.Errorf("found pictures where there are none: %v", got)
	}
}

func TestAddressReadsWhatABrowserReads(t *testing.T) {
	for raw, want := range map[string]string{
		`https:\\img.example.test\a\p.png?q=\x`: `https://img.example.test/a/p.png?q=\x`,
		`HTTPS:///img.example.test/p.png`:       `https://img.example.test/p.png`,
		`\\img.example.test/p.png`:              `https://img.example.test/p.png`,
		"http://img.exam\tple.test/p\n.png":     `http://img.example.test/p.png`,
		`/p.png`:                                ``,
		`p.png?u=https://img.example.test/`:     ``,
		`data:image/png;base64,//AA`:            ``,
		`cid:a//b`:                              ``,
	} {
		if got := Address(raw); got != want {
			t.Errorf("Address(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A sender decides how the markup is written, so what counts is the page a
// browser builds from it.
func TestReplaceReachesWhatABrowserLoads(t *testing.T) {
	const p = "https://img.example.test/p.png"
	for name, body := range map[string]string{
		"escaped function":     `<p style="background:\75rl(` + p + `)">x</p>`,
		"image-set":            `<p style="background:image-set('` + p + `' 1x)">x</p>`,
		"custom property":      `<p style="--a:'` + p + `';background:image-set(var(--a) 1x)">x</p>`,
		"import":               `<style>@import '` + p + `';</style>`,
		"open style":           `<style>p{background:url(` + p + `)}`,
		"svg style":            `<svg><style>p{background:u<![CDATA[rl(` + p + `)]]>}</style></svg>`,
		"svg attribute":        `<svg><rect mask="\75rl(` + p + `)"/></svg>`,
		"filter picture":       `<svg><filter><feImage href="` + p + `"/></filter></svg>`,
		"image element":        `<image src="` + p + `">`,
		"attribute in comment": `<!-- <a title=" --><img src="` + p + `"><!-- "> -->`,
		"attribute in text":    `<textarea><a title="</textarea><img src=` + p + `>">x`,
		"end tag":              `</p title='><i title="'><img src=` + p + `>">`,
		"changes when read":    `<svg></p><style><a id="</style><img src=` + p + `>">`,
		"base":                 `<!--<base href="https://other.example.test/">--><base href="https://img.example.test/"><img src="p.png">`,
	} {
		if found, _ := Extract(body); len(found) == 0 {
			t.Errorf("%s: nothing found", name)
		}
		got, err := Replace(body, func(string) (string, bool) { return CachedURLPrefix + "x", true })
		if err != nil || strings.Contains(got, `"`+p) || strings.Contains(got, "("+p) || !strings.Contains(got, CachedURLPrefix) {
			t.Errorf("%s: %v\n%s", name, err, got)
		}
		if again, err := Replace(got, func(address string) (string, bool) { return "", true }); err != nil || again != got {
			t.Errorf("%s: reads differently the second time\n%s\n%s", name, got, again)
		}
	}
}

func TestReplaceKeepsTheRestOfTheMessage(t *testing.T) {
	const body = `<html dir="rtl"><body bgcolor="#eee"><p style="font-family:'Open Sans'">a &amp; b</p><img src="cid:x" alt="a &gt; b"/><a href="https://example.test/?a=1&amp;copy=2">c</a></body></html>`
	got, err := Replace(body, func(string) (string, bool) { return "", true })
	want := `<html dir="rtl"><body bgcolor="#eee"><p style="font-family:&#39;Open Sans&#39;">a &amp; b</p><img src="cid:x" alt="a &gt; b"/><a href="https://example.test/?a=1&amp;copy=2">c</a>`
	if err != nil || got != want {
		t.Errorf("%v\n got %s\nwant %s", err, got, want)
	}
}

// Text about markup stays text when the body is written out again.
func TestReplaceKeepsMarkupWrittenAsText(t *testing.T) {
	const text = `&lt;img src=https://img.example.test/p.png&gt;`
	for _, tag := range []string{"noscript", "xmp", "p"} {
		body := "<" + tag + ">" + text + "</" + tag + ">"
		if tag == "xmp" {
			body = `<xmp><img src=https://img.example.test/p.png></xmp>`
		}
		got, err := Replace(body, func(address string) (string, bool) {
			t.Errorf("%s: asked for %s", tag, address)
			return "", true
		})
		if err != nil || !strings.Contains(got, text) {
			t.Errorf("%s: %v %s", tag, err, got)
		}
	}
}

func TestReplaceTakesOutAnAnimatedAddress(t *testing.T) {
	got, err := Replace(`<svg><image><set attributeName="href" to="https://img.example.test/p.png"/></image><animate attributeName="href" values="https://img.example.test/q.png"/></svg>`, func(string) (string, bool) { return "", false })
	if err != nil || strings.Contains(got, "example.test") {
		t.Errorf("%v %s", err, got)
	}
}

func TestReplaceRefusesWhatItCannotRead(t *testing.T) {
	if got, err := Replace(strings.Repeat("<b>", 1000)+`<img src="https://img.example.test/p.png">`, func(string) (string, bool) { return "", false }); err == nil || got != "" {
		t.Errorf("answered %q", got)
	}
}
