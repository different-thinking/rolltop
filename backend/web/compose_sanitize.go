// File overview: Allowlist sanitizer for HTML embedded into composed mail.

package web

import (
	"html"
	"strings"

	nethtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// composeDroppedElements are removed together with everything inside them:
// their content is code, a document of its own, or a foreign namespace with
// parsing rules this sanitizer does not want to reason about.
var composeDroppedElements = map[string]bool{
	"script": true, "style": true, "head": true, "title": true, "iframe": true,
	"object": true, "embed": true, "applet": true, "svg": true, "math": true,
	"template": true, "noscript": true, "noembed": true, "noframes": true,
	"frame": true, "frameset": true, "plaintext": true, "xmp": true,
	"textarea": true, "select": true,
}

// composeAllowedElements is the markup a quoted message keeps. An element that
// is on neither list is unwrapped: it goes, what it contains stays.
var composeAllowedElements = map[string]bool{
	"a": true, "abbr": true, "address": true, "article": true, "aside": true,
	"b": true, "bdi": true, "bdo": true, "big": true, "blockquote": true,
	"br": true, "caption": true, "center": true, "cite": true, "code": true,
	"col": true, "colgroup": true, "dd": true, "del": true, "dfn": true,
	"div": true, "dl": true, "dt": true, "em": true, "figcaption": true,
	"figure": true, "font": true, "footer": true, "h1": true, "h2": true,
	"h3": true, "h4": true, "h5": true, "h6": true, "header": true, "hr": true,
	"i": true, "img": true, "ins": true, "kbd": true, "li": true, "main": true,
	"mark": true, "ol": true, "p": true, "pre": true, "q": true, "s": true,
	"samp": true, "section": true, "small": true, "span": true, "strike": true,
	"strong": true, "sub": true, "sup": true, "table": true, "tbody": true,
	"td": true, "tfoot": true, "th": true, "thead": true, "time": true,
	"tr": true, "tt": true, "u": true, "ul": true, "var": true, "wbr": true,
}

var composeAllowedAttrs = map[string]bool{
	"abbr": true, "align": true, "alt": true, "bgcolor": true, "border": true,
	"cellpadding": true, "cellspacing": true, "cite": true, "class": true,
	"color": true, "cols": true, "colspan": true, "datetime": true, "dir": true,
	"face": true, "headers": true, "height": true, "hspace": true, "lang": true,
	"noshade": true, "nowrap": true, "rel": true, "reversed": true,
	"role": true, "rowspan": true, "scope": true, "size": true, "span": true,
	"start": true, "style": true, "summary": true, "target": true, "title": true,
	"type": true, "valign": true, "value": true, "vspace": true, "width": true,
}

// sanitizeComposeHTML strips active content from HTML being embedded into
// composed mail while preserving ordinary formatting, links, and image sources,
// so rich forwarded messages do not collapse into garbled text.
//
// The result is written into the editor, which is part of the app's own
// document and not a sandboxed frame. It is therefore built from a parsed tree
// and an allowlist: removing patterns from the source text can assemble a new
// tag out of the pieces around the removed one, and a tree cannot.
func sanitizeComposeHTML(value string) string {
	value = strings.ReplaceAll(value, "\x00", "")
	if !strings.ContainsAny(value, "<&") {
		return strings.TrimSpace(value)
	}
	context := &nethtml.Node{Type: nethtml.ElementNode, Data: "div", DataAtom: atom.Div}
	nodes, err := nethtml.ParseFragment(strings.NewReader(value), context)
	if err != nil {
		// The parser refuses markup nested past its limit. What the reader
		// wrote to be read is still worth quoting, as text.
		return strings.TrimSpace(html.EscapeString(composeHTMLTextOnly(value)))
	}
	root := &nethtml.Node{Type: nethtml.ElementNode, Data: "div", DataAtom: atom.Div}
	for _, node := range nodes {
		appendSanitizedComposeNode(root, node)
	}
	var b strings.Builder
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		if err := nethtml.Render(&b, child); err != nil {
			return strings.TrimSpace(html.EscapeString(composeHTMLTextOnly(value)))
		}
	}
	return strings.TrimSpace(b.String())
}

func appendSanitizedComposeNode(parent, node *nethtml.Node) {
	switch node.Type {
	case nethtml.TextNode:
		parent.AppendChild(&nethtml.Node{Type: nethtml.TextNode, Data: node.Data})
	case nethtml.ElementNode:
		name := strings.ToLower(node.Data)
		if node.Namespace != "" || composeDroppedElements[name] {
			return
		}
		target := parent
		if composeAllowedElements[name] {
			target = &nethtml.Node{
				Type:     nethtml.ElementNode,
				Data:     name,
				DataAtom: atom.Lookup([]byte(name)),
				Attr:     sanitizedComposeAttrs(name, node.Attr),
			}
			parent.AppendChild(target)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			appendSanitizedComposeNode(target, child)
		}
	}
}

func sanitizedComposeAttrs(element string, attrs []nethtml.Attribute) []nethtml.Attribute {
	var kept []nethtml.Attribute
	for _, attr := range attrs {
		if attr.Namespace != "" {
			continue
		}
		name := strings.ToLower(attr.Key)
		value := attr.Val
		switch {
		case name == "href" && element == "a":
			if !composeLinkAllowed(value) {
				value = "#"
			}
		case name == "src" && element == "img":
			if !composeImageSourceAllowed(value) {
				continue
			}
		case !composeAllowedAttrs[name]:
			continue
		}
		kept = append(kept, nethtml.Attribute{Key: name, Val: value})
	}
	return kept
}

// urlScheme reads the scheme a browser would act on: it ignores whitespace and
// control characters in front of and inside it. A reference without one is
// relative and answers "".
func urlScheme(value string) string {
	value = strings.Map(func(r rune) rune {
		if r <= ' ' || r == 0x7f {
			return -1
		}
		return r
	}, value)
	end := strings.IndexAny(value, ":/?#")
	if end < 0 || value[end] != ':' {
		return ""
	}
	return strings.ToLower(value[:end])
}

func composeLinkAllowed(value string) bool {
	switch urlScheme(value) {
	case "http", "https", "mailto", "tel", "sms", "cid":
		return true
	case "":
		// A fragment stays inside the message. Anything else relative was
		// written for the sender's server and would lead into Rolltop.
		trimmed := strings.TrimSpace(value)
		return trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//")
	}
	return false
}

func composeImageSourceAllowed(value string) bool {
	switch urlScheme(value) {
	case "http", "https", "cid", "":
		return true
	case "data":
		lower := strings.ToLower(strings.TrimSpace(value))
		return strings.HasPrefix(lower, "data:image/") && !strings.HasPrefix(lower, "data:image/svg")
	}
	return false
}

// composeHTMLTextOnly reads the visible text without building a tree.
func composeHTMLTextOnly(value string) string {
	var b strings.Builder
	tokenizer := nethtml.NewTokenizer(strings.NewReader(value))
	skipped := ""
	for {
		switch tokenizer.Next() {
		case nethtml.ErrorToken:
			return b.String()
		case nethtml.StartTagToken:
			name, _ := tokenizer.TagName()
			if skipped == "" && composeDroppedElements[string(name)] {
				skipped = string(name)
			}
			b.WriteString(" ")
		case nethtml.EndTagToken:
			name, _ := tokenizer.TagName()
			if skipped == string(name) {
				skipped = ""
			}
			b.WriteString(" ")
		case nethtml.TextToken:
			if skipped == "" {
				b.Write(tokenizer.Text())
			}
		}
	}
}
