package htmltag

import (
	"reflect"
	"strings"
	"testing"
	"time"

	nethtml "golang.org/x/net/html"
)

// A tag has to end, and to carry the attributes, a browser gives it. The
// tokenizer reads it by the same specification and is the second opinion.
func TestReadsTagsAsABrowserDoes(t *testing.T) {
	for _, tag := range []string{
		`<a href=/x>`, `<a href="/x">`, `<A HREF='/x'>`, `<a title="a > b" href=/x>`,
		`<a b"c href=/x>`, `<a b'c d"e href=/x>`, `<a = href=/x>`, `<a =href=/x>`, `<b =">`,
		`<a == href=/x>`, `<a b= href>`, `<a b=>`, `<a b/c=d/>`, `<a b="1"c="2">`, `<a b="1"/c='2'/>`,
		`<br/>`, `<br / >`, `<a/href=/x>`, `<a b = "c" d>`, "<a\nb\t=\n'c'>", `<a b=c"d>`, `<a b="">`, `<a-b.c d>`,
		`<li<link rel=x>`,
	} {
		tokenizer := nethtml.NewTokenizer(strings.NewReader(tag + `tail`))
		tokenizer.Next()
		raw := string(tokenizer.Raw())
		token := tokenizer.Token()
		if end := tagEnd(tag+`tail`, 0); end != len(raw) {
			t.Errorf("%q ends at %d, a browser at %q", tag, end, raw)
		}
		if got := Name(tag); got != token.Data {
			t.Errorf("%q opens %q, a browser reads %q", tag, got, token.Data)
		}
		var got, want []string
		EachAttr(tag, func(name, value string) { got = append(got, strings.ToLower(name)+"|"+value) })
		for _, attr := range token.Attr {
			want = append(want, attr.Key+"|"+attr.Val)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q carries %q, a browser reads %q", tag, got, want)
		}
	}
}

func TestReadingCostStaysWithTheSize(t *testing.T) {
	for name, body := range map[string]string{
		"open tags":   strings.Repeat(`<a "`, 200_000),
		"open values": strings.Repeat(`<a b="`, 130_000),
		"attributes":  "<a " + strings.Repeat("b=c ", 200_000) + ">",
		"equals":      "<a " + strings.Repeat("= ", 400_000) + ">",
		"no end":      strings.Repeat(`<a/c=<a/c=`, 80_000) + `">"`,
		"names":       strings.Repeat(`<a`, 400_000) + ` b=">"`,
	} {
		started := time.Now()
		Replace(body, func(tag string) string {
			return RewriteAttrs(tag, func(string, string, string) (string, bool) { return "", false })
		})
		if took := time.Since(started); took > 5*time.Second {
			t.Errorf("%s: %d bytes took %v", name, len(body), took)
		} else {
			t.Logf("%s: %v", name, took)
		}
	}
}

// The pattern takes over where a tag does not end, so it has to read every other
// tag as the reader does.
func TestPatternAndReaderAgree(t *testing.T) {
	const letters = "<<aA=\"'>/ \n"
	state := uint32(1)
	for range 200_000 {
		text := make([]byte, 12)
		for i := range text {
			state = state*1664525 + 1013904223
			text[i] = letters[state>>16%uint32(len(letters))]
		}
		body := "<a" + string(text)
		end := tagEnd(body, 0)
		if end < 0 {
			continue
		}
		if loc := tagRE.FindStringIndex(body); loc == nil || loc[0] != 0 || loc[1] != end {
			t.Fatalf("%q ends at %d, the pattern says %v", body, end, loc)
		}
	}
}

func TestReplace(t *testing.T) {
	upper := func(tag string) string { return strings.ToUpper(tag) }
	for body, want := range map[string]string{
		`a <b c="d > e">x</b> < 1 <i>`: `a <B C="D > E">x</b> < 1 <I>`,
		`<b><i x="open><u>`:            `<B><I X="OPEN><U>`,
		`plain`:                        `plain`,
	} {
		if got := Replace(body, upper); got != want {
			t.Errorf("%q => %q, want %q", body, got, want)
		}
	}
}
