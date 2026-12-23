// Package cssref finds the addresses CSS loads something from, reading the text
// token by token the way a browser does. An address can be written without the
// letters of url( - in escapes, or as a plain string a function takes - and a
// quote or a comment inside one token hides what a pattern would match in it.
package cssref

import (
	"strings"
	"unicode/utf8"
)

// Rewrite calls visit with every address css names, decoded, and puts what it
// answers in its place. "" takes the reference out; ok false leaves it as it is.
func Rewrite(css string, visit func(address string) (replacement string, ok bool)) string {
	s := scanner{css: css, visit: visit}
	s.run()
	if s.last == 0 {
		return css
	}
	s.out.WriteString(css[s.last:])
	return s.out.String()
}

// Each calls visit with every address css names.
func Each(css string, visit func(address string)) {
	Rewrite(css, func(address string) (string, bool) {
		visit(address)
		return "", false
	})
}

type scanner struct {
	css   string
	visit func(string) (string, bool)
	at    int
	out   strings.Builder
	// last is how far css has been written to out.
	last int
}

func (s *scanner) replace(start, end int, with string) {
	s.out.WriteString(s.css[s.last:start])
	s.out.WriteString(with)
	s.last = end
}

func (s *scanner) run() {
	var (
		// open holds the brackets that are open, a function by its name.
		open []string
		// property is the declaration being read; word the name just before.
		property, word string
		// imports and selects say what the token before this one makes of a
		// string: the address of an @import, or the value a selector compares.
		imports, selects bool
	)
	for s.at < len(s.css) {
		start := s.at
		c := s.css[start]
		switch {
		case isSpace(c):
			s.at++
			continue
		case strings.HasPrefix(s.css[start:], "/*"):
			s.skipComment()
			continue
		case c == '"' || c == '\'':
			value, ok := s.readString()
			function := "{"
			if len(open) > 0 {
				function = open[len(open)-1]
			}
			shown := (property == "content" || property == "quotes") && function == "{"
			if ok && (imports || loads(function) || !selects && !shown && absolute(value)) {
				if with, ok := s.visit(value); ok {
					text := `"` + escapes.Replace(with) + `"`
					if with == "" && imports {
						text = "none"
					}
					s.replace(start, s.at, text)
				}
			}
			word, imports, selects = "", false, false
			continue
		case strings.HasPrefix(s.css[start:], "<!--"):
			s.at += len("<!--")
		case s.startsNumber():
			s.skipNumber()
			if s.startsName() {
				s.readName()
			}
		case c == '#' || c == '@':
			s.at++
			if c == '#' && s.at < len(s.css) && (isNameByte(s.css[s.at]) || s.startsEscape(s.at)) {
				s.readName()
			} else if c == '@' && s.startsName() {
				if strings.EqualFold(s.readName(), "import") {
					word, imports, selects = "", true, false
					continue
				}
			}
		case s.startsName():
			name := strings.ToLower(s.readName())
			if s.at == len(s.css) || s.css[s.at] != '(' {
				word, imports, selects = name, false, false
				continue
			}
			s.at++
			if name != "url" || !s.readURL(start) {
				open = append(open, name)
			}
		default:
			s.at++
			switch c {
			case '(', '[', '{':
				open = append(open, string(c))
			case ')', ']', '}':
				if len(open) > 0 && closes(c, open[len(open)-1]) {
					open = open[:len(open)-1]
				}
			case ':':
				if word != "" {
					property = word
				}
			}
			if c == ';' || c == '{' || c == '}' {
				property = ""
			}
			word, imports, selects = "", false, c == '='
			continue
		}
		word, imports, selects = "", false, false
	}
}

// loads names the functions that take the address of a picture as a string.
func loads(function string) bool {
	switch function {
	case "url", "src", "image", "image-set", "-webkit-image-set":
		return true
	}
	return false
}

// absolute reports a string that names a web address wherever it stands: a
// custom property hands its value on to a function that loads it.
func absolute(value string) bool {
	value = strings.TrimLeft(strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, value), controls)
	if len(value) >= 2 && strings.Trim(value[:2], `/\`) == "" {
		return true
	}
	scheme, _, found := strings.Cut(value, ":")
	return found && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https"))
}

// controls are the characters a browser drops from the front of an address.
var controls = func() string {
	var b strings.Builder
	for c := range rune(0x21) {
		b.WriteRune(c)
	}
	return b.String()
}()

func closes(c byte, open string) bool {
	switch c {
	case ']':
		return open == "["
	case '}':
		return open == "{"
	}
	return open != "[" && open != "{"
}

// readURL reads on behind "url(". It answers false for a string with more than
// the address behind it, which is read like any other function.
func (s *scanner) readURL(start int) bool {
	at := s.at
	s.skipSpace()
	if s.at < len(s.css) && (s.css[s.at] == '"' || s.css[s.at] == '\'') {
		value, ok := s.readString()
		s.skipSpace()
		if ended := s.at == len(s.css); !ok || !ended && s.css[s.at] != ')' {
			s.at = at
			return false
		} else if !ended {
			s.at++
		}
		s.visitURL(start, value)
		return true
	}
	var value strings.Builder
	for s.at < len(s.css) {
		c := s.css[s.at]
		switch {
		case isSpace(c):
			s.skipSpace()
			if s.at < len(s.css) && s.css[s.at] != ')' {
				s.skipBadURL()
				return true
			}
			continue
		case c == ')':
			s.at++
			s.visitURL(start, value.String())
			return true
		case s.startsEscape(s.at):
			value.WriteRune(s.readEscape())
			continue
		case c == '"' || c == '\'' || c == '(' || c == '\\' || c < ' ' || c == 0x7f:
			s.skipBadURL()
			return true
		}
		value.WriteByte(c)
		s.at++
	}
	s.visitURL(start, value.String())
	return true
}

func (s *scanner) visitURL(start int, value string) {
	with, ok := s.visit(value)
	if !ok {
		return
	}
	// "none" is the one replacement that stays inert wherever an address can
	// stand: it is a valid background or list image, and it makes the source of
	// an @font-face and an @import invalid, which are then left out.
	text := "none"
	if with != "" {
		text = "url(" + escapes.Replace(with) + ")"
	}
	s.replace(start, s.at, text)
}

// skipBadURL passes what a browser drops of an address it cannot read.
func (s *scanner) skipBadURL() {
	for s.at < len(s.css) {
		if s.startsEscape(s.at) {
			s.readEscape()
			continue
		}
		s.at++
		if s.css[s.at-1] == ')' {
			return
		}
	}
}

// readString reads a quoted string; ok is false for one a line break ends.
func (s *scanner) readString() (value string, ok bool) {
	end := s.css[s.at]
	var b strings.Builder
	for s.at++; s.at < len(s.css); {
		c := s.css[s.at]
		switch {
		case c == end:
			s.at++
			return b.String(), true
		case isNewline(c):
			return "", false
		case s.startsEscape(s.at):
			b.WriteRune(s.readEscape())
			continue
		case c == '\\':
			// A backslash before a line break continues the string.
			s.at++
			if strings.HasPrefix(s.css[s.at:], "\r\n") {
				s.at++
			}
			s.at++
			continue
		}
		b.WriteByte(c)
		s.at++
	}
	return b.String(), true
}

func (s *scanner) readName() string {
	var b strings.Builder
	for s.at < len(s.css) {
		switch c := s.css[s.at]; {
		case isNameByte(c):
			b.WriteByte(c)
			s.at++
		case s.startsEscape(s.at):
			b.WriteRune(s.readEscape())
		default:
			return b.String()
		}
	}
	return b.String()
}

// startsEscape reports a backslash that escapes what follows it.
func (s *scanner) startsEscape(at int) bool {
	return at < len(s.css) && s.css[at] == '\\' && (at+1 == len(s.css) || !isNewline(s.css[at+1]))
}

func (s *scanner) readEscape() rune {
	s.at++
	if s.at == len(s.css) {
		return utf8.RuneError
	}
	code, digits := rune(0), 0
	for ; digits < 6 && s.at < len(s.css); digits++ {
		digit := hexDigit(s.css[s.at])
		if digit < 0 {
			break
		}
		code = code*16 + digit
		s.at++
	}
	if digits == 0 {
		r, size := utf8.DecodeRuneInString(s.css[s.at:])
		s.at += size
		return r
	}
	if strings.HasPrefix(s.css[s.at:], "\r\n") {
		s.at += 2
	} else if s.at < len(s.css) && isSpace(s.css[s.at]) {
		s.at++
	}
	if code == 0 || !utf8.ValidRune(code) {
		return utf8.RuneError
	}
	return code
}

func (s *scanner) startsName() bool {
	at := s.at
	if at < len(s.css) && s.css[at] == '-' {
		at++
		if at < len(s.css) && s.css[at] == '-' {
			return true
		}
	}
	if at == len(s.css) {
		return false
	}
	c := s.css[at]
	return isNameByte(c) && c != '-' && !isDigit(c) || s.startsEscape(at)
}

func (s *scanner) startsNumber() bool {
	at := s.at
	if s.css[at] == '+' || s.css[at] == '-' {
		at++
	}
	if at < len(s.css) && s.css[at] == '.' {
		at++
	}
	return at < len(s.css) && isDigit(s.css[at])
}

func (s *scanner) skipNumber() {
	digits := func() {
		for s.at < len(s.css) && isDigit(s.css[s.at]) {
			s.at++
		}
	}
	if s.css[s.at] == '+' || s.css[s.at] == '-' {
		s.at++
	}
	digits()
	if s.at+1 < len(s.css) && s.css[s.at] == '.' && isDigit(s.css[s.at+1]) {
		s.at++
		digits()
	}
	if s.at < len(s.css) && (s.css[s.at] == 'e' || s.css[s.at] == 'E') {
		at := s.at + 1
		if at < len(s.css) && (s.css[at] == '+' || s.css[at] == '-') {
			at++
		}
		if at < len(s.css) && isDigit(s.css[at]) {
			s.at = at
			digits()
		}
	}
}

func (s *scanner) skipSpace() {
	for s.at < len(s.css) && isSpace(s.css[s.at]) {
		s.at++
	}
}

func (s *scanner) skipComment() {
	end := strings.Index(s.css[s.at+2:], "*/")
	if end < 0 {
		s.at = len(s.css)
		return
	}
	s.at += end + 4
}

// escapes writes the characters that would end an address, a string or the
// element they stand in.
var escapes = strings.NewReplacer(`\`, `\5c `, `"`, `\22 `, `'`, `\27 `, `<`, `\3c `,
	`(`, `\28 `, `)`, `\29 `, ` `, `\20 `, "\t", `\9 `, "\n", `\a `, "\r", `\d `, "\f", `\c `)

func hexDigit(c byte) rune {
	switch {
	case isDigit(c):
		return rune(c - '0')
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return rune(c-'A') + 10
	}
	return -1
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || isDigit(c) || c == '-' || c == '_' || c >= utf8.RuneSelf
}

func isNewline(c byte) bool { return c == '\n' || c == '\r' || c == '\f' }

func isSpace(c byte) bool { return c == ' ' || c == '\t' || isNewline(c) }
