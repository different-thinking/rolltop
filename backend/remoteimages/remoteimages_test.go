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

	got := Extract(html)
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
		for _, candidate := range Extract(body) {
			cache[Hash(candidate.URL)] = CachedURL(Hash(candidate.URL))
		}
		if len(cache) == 0 {
			t.Errorf("nothing found in %s", body)
		}
		if got := ReplaceCached(body, cache); strings.Contains(got, "img.example.test") || !strings.Contains(got, CachedURLPrefix) {
			t.Errorf("%s\n=> %s", body, got)
		}
	}
	if got := Extract(`<a title='<img src="https://img.example.test/p.png">' href="https://example.test/">x</a><script src="https://example.test/x.js"></script>`); len(got) != 0 {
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
