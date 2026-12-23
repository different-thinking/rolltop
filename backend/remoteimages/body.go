// File overview: Finding and rewriting the remote pictures of a message body, in
// the tree a browser builds from it.

package remoteimages

import (
	"errors"
	"net/url"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"

	"rolltop/backend/cssref"
	"rolltop/backend/htmltag"
)

// maxPasses bounds how often a body is rewritten until reading it again changes
// nothing.
const maxPasses = 5

var errUnstableBody = errors.New("message body reads differently each time it is parsed")

// Extract finds the remote pictures a body asks for, in its elements and its
// CSS. An error means that the body is nested too deeply to be read.
func Extract(bodyHTML string) ([]Candidate, error) {
	seen := map[string]bool{}
	var out []Candidate
	doc, err := parse(bodyHTML)
	if err != nil {
		return nil, err
	}
	walker{visit: func(address, source string) (string, bool) {
		if len(out) < MaxImagesPerMessage && !seen[address] {
			seen[address] = true
			out = append(out, Candidate{URL: address, Source: source})
		}
		return "", false
	}}.document(doc)
	return out, nil
}

// ReplaceCached points every picture the cache answers for at its route.
func ReplaceCached(bodyHTML string, cache map[string]string) string {
	out, err := Replace(bodyHTML, func(address string) (string, bool) {
		route, ok := cache[Hash(address)]
		return route, ok
	})
	if err != nil {
		return bodyHTML
	}
	return out
}

// Replace puts what lookup answers in place of the address of every remote
// picture of a body: "" takes the picture out, ok false leaves it as it is.
//
// The body is parsed and written out again, so that whatever reads the result
// finds the elements that were looked at here. A sender can write markup that
// becomes something else once it is written out, which is why this goes on until
// the result reads as itself. An error means that no such result was found, and
// the body must then not be shown with its pictures.
func Replace(bodyHTML string, lookup func(address string) (replacement string, ok bool)) (string, error) {
	w := walker{rewrites: true, visit: func(address, _ string) (string, bool) { return lookup(address) }}
	for range maxPasses {
		doc, err := parse(bodyHTML)
		if err != nil {
			return "", err
		}
		w.document(doc)
		out, err := render(doc)
		if err != nil {
			return "", err
		}
		if out == bodyHTML {
			return out, nil
		}
		bodyHTML = out
	}
	return "", errUnstableBody
}

// parse reads a body as the document it is shown in does: inside a <body> of a
// page in standards mode, where no script runs.
func parse(bodyHTML string) (*html.Node, error) {
	return html.ParseWithOptions(strings.NewReader("<!doctype html><html><head></head><body>"+bodyHTML), html.ParseOptionEnableScripting(false))
}

// render writes a parsed body out without the document around it. What the
// message gave that document's own elements stays with their tags, from which a
// browser takes it again.
func render(doc *html.Node) (string, error) {
	var b strings.Builder
	for root := doc.FirstChild; root != nil; root = root.NextSibling {
		if root.DataAtom != atom.Html {
			continue
		}
		for body := root.FirstChild; body != nil; body = body.NextSibling {
			if body.DataAtom != atom.Body {
				continue
			}
			for _, outer := range []*html.Node{root, body} {
				if len(outer.Attr) == 0 {
					continue
				}
				tag := html.Token{Type: html.StartTagToken, Data: outer.Data, Attr: outer.Attr}
				b.WriteString(tag.String())
			}
			for child := body.FirstChild; child != nil; child = child.NextSibling {
				if err := html.Render(&b, child); err != nil {
					return "", err
				}
			}
		}
	}
	return b.String(), nil
}

// walker visits the pictures of a parsed body.
type walker struct {
	visit func(address, source string) (replacement string, ok bool)
	// rewrites says that the tree is written out again.
	rewrites bool
	base     *url.URL
}

func (w walker) document(doc *html.Node) {
	w.base = documentBase(doc)
	w.children(doc)
}

func (w walker) children(parent *html.Node) {
	for n := parent.FirstChild; n != nil; {
		next := n.NextSibling
		if w.node(n) {
			w.children(n)
		} else {
			parent.RemoveChild(n)
		}
		n = next
	}
}

// node visits one node and says whether it stays.
func (w walker) node(n *html.Node) bool {
	if n.Type == html.CommentNode {
		return !w.rewrites
	}
	if n.Type != html.ElementNode {
		return true
	}
	switch strings.ToLower(n.Data) {
	case "script", "iframe", "noembed", "noframes":
		// Never shown, and their text is no markup until somebody reads it as
		// such.
		return !w.rewrites
	case "set", "animate":
		// An animation puts an address into an attribute after the page loaded.
		if n.Namespace != "" {
			return !w.rewrites
		}
	case "xmp", "plaintext":
		if w.rewrites {
			n.Data, n.DataAtom = "pre", atom.Pre
		}
	case "base":
		// One that sets nothing here must not set something for a later reader.
		return !w.rewrites || w.base != nil
	case "noscript":
		// Its text is written out unescaped and would come back as markup.
		if w.rewrites && n.Namespace == "" {
			n.Data, n.DataAtom = "span", atom.Span
		}
	case "style":
		w.style(n)
	}
	kept, attrs := true, n.Attr[:0]
	for _, attr := range n.Attr {
		name := strings.ToLower(attr.Key)
		if attr.Namespace != "" {
			name = attr.Namespace + ":" + name
		}
		value, removed := w.attribute(n, name, attr.Val)
		if removed && n.Data == "img" {
			kept = false
		}
		if removed && value == "" {
			continue
		}
		attr.Val = value
		attrs = append(attrs, attr)
	}
	n.Attr = attrs
	return kept
}

// attribute returns an attribute's value with its pictures rewritten, and
// whether one was taken out.
func (w walker) attribute(n *html.Node, name, value string) (out string, removed bool) {
	switch source := imageAttrSource(n, name); source {
	case "":
		if name == "style" || n.Namespace == "svg" && cssAttrs[name] {
			return cssref.Rewrite(value, w.css), false
		}
		return value, false
	case "srcset":
		candidates := htmltag.Srcset(value)
		kept, changed := candidates[:0], false
		for _, candidate := range candidates {
			replacement, ok := w.reference(candidate.URL, source)
			changed = changed || ok
			if ok && replacement == "" {
				removed = true
				continue
			}
			if ok {
				candidate.URL = replacement
			}
			kept = append(kept, candidate)
		}
		if !changed {
			return value, false
		}
		return htmltag.JoinSrcset(kept), removed
	default:
		replacement, ok := w.reference(value, source)
		if !ok {
			return value, false
		}
		return replacement, replacement == ""
	}
}

// style rewrites a style sheet. In SVG one may hold elements, whose text is not
// part of it.
func (w walker) style(n *html.Node) {
	var css strings.Builder
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if child.Type == html.TextNode {
			css.WriteString(child.Data)
		}
	}
	text := cssref.Rewrite(css.String(), w.css)
	if !w.rewrites {
		return
	}
	for n.FirstChild != nil {
		n.RemoveChild(n.FirstChild)
	}
	if text != "" {
		n.AppendChild(&html.Node{Type: html.TextNode, Data: text})
	}
}

func (w walker) css(raw string) (string, bool) { return w.reference(raw, "css-url") }

// reference asks about one address as the message wrote it.
func (w walker) reference(raw, source string) (string, bool) {
	address := remoteAddress(raw)
	if address == "" && w.base != nil {
		address = w.resolve(raw)
	}
	if address == "" {
		return "", false
	}
	return w.visit(address, source)
}

// resolve returns the remote address a relative one names under the base of the
// message. The routes Rolltop writes into a body are never the sender's.
func (w walker) resolve(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, CachedURLPrefix) {
		return ""
	}
	ref, err := url.Parse(lineBreaks.Replace(raw))
	if err != nil || ref.IsAbs() {
		return ""
	}
	return remoteAddress(w.base.ResolveReference(ref).String())
}

// Base returns the base a body declares for its relative addresses, nil when it
// names no server of its own or the body cannot be read. Whoever resolves one
// asks here: a base that only one reader sees sends a picture past the other.
func Base(bodyHTML string) *url.URL {
	doc, err := parse(bodyHTML)
	if err != nil {
		return nil
	}
	return documentBase(doc)
}

// documentBase returns the address the first <base> with one sets, when it
// names a server of its own.
func documentBase(n *html.Node) *url.URL {
	href, found := "", false
	var find func(n *html.Node)
	find = func(n *html.Node) {
		if found {
			return
		}
		if n.Type == html.ElementNode && n.DataAtom == atom.Base && n.Namespace == "" {
			for _, attr := range n.Attr {
				if attr.Key == "href" && !found {
					href, found = attr.Val, true
				}
			}
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			find(child)
		}
	}
	find(n)
	base, err := url.Parse(remoteAddress(href))
	if err != nil || base.Host == "" {
		return nil
	}
	return base
}

// imageAttrSource names the attributes a browser loads a picture from, and what
// a candidate found there is called; "" for every other attribute.
func imageAttrSource(n *html.Node, attr string) string {
	switch attr {
	case "srcset", "background", "poster":
		return attr
	case "src":
		if n.Data == "img" || n.Data == "input" {
			return "img-src"
		}
	case "href", "xlink:href":
		switch strings.ToLower(n.Data) {
		case "image", "feimage", "use":
			return "img-src"
		}
	}
	return ""
}

// cssAttrs are the attributes of SVG that hold a CSS value able to load
// something.
var cssAttrs = map[string]bool{
	"clip-path": true, "cursor": true, "fill": true, "filter": true, "marker": true,
	"marker-end": true, "marker-mid": true, "marker-start": true, "mask": true, "stroke": true,
}
