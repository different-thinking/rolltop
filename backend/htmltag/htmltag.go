// Package htmltag reads the tags of a mail body the way a browser does.
//
// Everything that rewrites a body or looks for the pictures in it asks here, so
// that no two of them disagree about where a tag ends or which attributes it
// carries: what one of them does not see, it cannot take out.
package htmltag

import (
	"regexp"
	"strings"
)

const (
	// attrName is an attribute's name. An equals sign belongs to it only as its
	// first character, which is where a browser takes one for a letter; a quote
	// is a letter anywhere in it.
	attrName = `(?:=[^\s/>=]*|[^\s/>=]+)`
	// attrValue is a value with its equals sign. Only right after that sign does
	// a quote open a value, and only a quoted value may hold a ">".
	attrValue = `\s*=\s*(?:"[^"]*"|'[^']*'|[^\s"'>][^\s>]*)?`

	// Attrs matches the attributes of a tag up to the ">" that ends it. An
	// attribute needs no whitespace in front of it: a browser starts a new one at
	// whatever follows a quoted value, and a solidus separates them too.
	Attrs = `(?:[\s/]*` + attrName + `(?:` + attrValue + `)?)*[\s/]*>`
)

// tagRE matches one start tag. It is what tagEnd reads by hand, and stands in
// for it where a tag does not end: see each.
var tagRE = regexp.MustCompile(`(?is)<[a-z][^\s/>]*` + Attrs)

// each visits the start tags of a body in order.
func each(body string, visit func(start, end int)) {
	for at := 0; ; {
		next := strings.IndexByte(body[at:], '<')
		if next < 0 {
			return
		}
		start := at + next
		at = start + 1
		if at >= len(body) || !isLetter(body[at]) {
			continue
		}
		end := tagEnd(body, start)
		if end < 0 {
			// The body ends inside this tag, so it was read to its end for
			// nothing. Doing that for every tag behind it as well would cost the
			// square of its size; the pattern reads on in one go.
			for _, loc := range tagRE.FindAllStringIndex(body[start:], -1) {
				visit(start+loc[0], start+loc[1])
			}
			return
		}
		visit(start, end)
		at = end
	}
}

// Each calls visit for every start tag of a body.
func Each(body string, visit func(tag string)) {
	each(body, func(start, end int) { visit(body[start:end]) })
}

// Replace puts what replace answers in place of every start tag of a body.
func Replace(body string, replace func(tag string) string) string {
	var b strings.Builder
	last := 0
	each(body, func(start, end int) {
		tag := body[start:end]
		replaced := replace(tag)
		if replaced == tag {
			return
		}
		b.WriteString(body[last:start])
		b.WriteString(replaced)
		last = end
	})
	if last == 0 {
		return body
	}
	b.WriteString(body[last:])
	return b.String()
}

// tagEnd returns where the tag that starts at start ends, behind its ">", and -1
// for one the body ends in.
func tagEnd(body string, start int) int {
	at := nameEnd(body, start)
	for {
		attr, ok := readAttr(body, at)
		if !ok {
			if attr.end < len(body) {
				return attr.end + 1
			}
			return -1
		}
		if attr.open {
			return -1
		}
		at = attr.end
	}
}

func nameEnd(tag string, start int) int {
	at := start + 1
	for at < len(tag) && !isSpace(tag[at]) && tag[at] != '/' && tag[at] != '>' {
		at++
	}
	return at
}

type attribute struct {
	name, value, quote string
	// end is where the attribute ends; without one, where the tag does.
	end int
	// open says that its value starts with a quote nothing closes.
	open bool
}

// readAttr reads the attribute at or after at; ok is false when the tag or the
// text ends there first.
func readAttr(text string, at int) (attr attribute, ok bool) {
	for at < len(text) && (isSpace(text[at]) || text[at] == '/') {
		at++
	}
	if at == len(text) || text[at] == '>' {
		return attribute{end: at}, false
	}
	start := at
	for at++; at < len(text) && !isSpace(text[at]) && text[at] != '/' && text[at] != '>' && text[at] != '='; {
		at++
	}
	attr = attribute{name: text[start:at], end: at}
	at = skipSpace(text, at)
	if at == len(text) || text[at] != '=' {
		return attr, true
	}
	at = skipSpace(text, at+1)
	attr.end = at
	if at == len(text) || text[at] == '>' {
		return attr, true
	}
	if quote := text[at]; quote == '"' || quote == '\'' {
		length := strings.IndexByte(text[at+1:], quote)
		if length < 0 {
			attr.open = true
			return attr, true
		}
		attr.value, attr.quote = text[at+1:at+1+length], string(quote)
		attr.end = at + length + 2
		return attr, true
	}
	start = at
	for at < len(text) && !isSpace(text[at]) && text[at] != '>' {
		at++
	}
	attr.value, attr.end = text[start:at], at
	return attr, true
}

// Name returns the element a tag opens, in lower case.
func Name(tag string) string {
	if len(tag) < 2 || tag[0] != '<' || !isLetter(tag[1]) {
		return ""
	}
	return strings.ToLower(tag[1:nameEnd(tag, 0)])
}

// RewriteAttrs walks a tag's attributes in order and lets rewrite replace whole
// `name=value` tokens. Matching attribute patterns against the raw tag instead
// would also match text that merely looks like an attribute inside another
// attribute's quoted value, and rewriting that text would break the quoting of
// the attribute it lives in.
func RewriteAttrs(tag string, rewrite func(name, value, quote string) (string, bool)) string {
	if Name(tag) == "" {
		return tag
	}
	var b strings.Builder
	last := 0
	for at := nameEnd(tag, 0); ; {
		attr, ok := readAttr(tag, at)
		if !ok {
			break
		}
		if replacement, ok := rewrite(attr.name, attr.value, attr.quote); ok {
			b.WriteString(tag[last:at])
			b.WriteString(" " + replacement)
			last = attr.end
		}
		at = attr.end
	}
	if last == 0 {
		return tag
	}
	b.WriteString(tag[last:])
	return b.String()
}

// EachAttr calls visit for every attribute of a tag.
func EachAttr(tag string, visit func(name, value string)) {
	RewriteAttrs(tag, func(name, value, _ string) (string, bool) {
		visit(name, value)
		return "", false
	})
}

// Attr returns the first value a tag gives an attribute, as it is written.
func Attr(tag, name string) string {
	found := ""
	EachAttr(tag, func(attr, value string) {
		if found == "" && strings.EqualFold(attr, name) {
			found = value
		}
	})
	return found
}

// Quote writes a value back as an attribute carries it, in the quotes the source
// used where they still fit.
func Quote(value, quote string) string {
	if quote == "'" && !strings.Contains(value, "'") {
		return "'" + value + "'"
	}
	return `"` + strings.ReplaceAll(value, `"`, "&quot;") + `"`
}

// SrcsetCandidate is one entry of a srcset.
type SrcsetCandidate struct {
	URL        string
	Descriptor string
}

// Srcset splits a srcset the way an HTML parser does: a candidate URL runs to
// the next whitespace, and only a comma that ends it separates candidates.
// Splitting on every comma instead would tear a URL whose path or payload
// contains one into invalid candidates.
func Srcset(value string) []SrcsetCandidate {
	out := make([]SrcsetCandidate, 0, 4)
	for i := 0; i < len(value); {
		for i < len(value) && (isSpace(value[i]) || value[i] == ',') {
			i++
		}
		if i >= len(value) {
			break
		}
		start := i
		for i < len(value) && !isSpace(value[i]) {
			i++
		}
		rawURL := value[start:i]
		if trimmed := strings.TrimRight(rawURL, ","); len(trimmed) < len(rawURL) {
			out = append(out, SrcsetCandidate{URL: trimmed})
			continue
		}
		for i < len(value) && isSpace(value[i]) {
			i++
		}
		descriptorStart := i
		for i < len(value) && value[i] != ',' {
			i++
		}
		descriptor := strings.TrimSpace(value[descriptorStart:i])
		if i < len(value) {
			i++
		}
		out = append(out, SrcsetCandidate{URL: rawURL, Descriptor: descriptor})
	}
	return out
}

// JoinSrcset writes candidates back as one attribute value.
func JoinSrcset(candidates []SrcsetCandidate) string {
	parts := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		parts = append(parts, strings.TrimSpace(candidate.URL+" "+candidate.Descriptor))
	}
	return strings.Join(parts, ", ")
}

func skipSpace(text string, at int) int {
	for at < len(text) && isSpace(text[at]) {
		at++
	}
	return at
}

func isLetter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func isSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\f'
}
