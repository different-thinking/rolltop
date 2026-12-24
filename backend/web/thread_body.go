// File overview: Conversation body clipping, quote handling, and forwarded-message preservation.

package web

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"rolltop/backend/remoteimages"
)

// fontFaceRE matches a web font's rule: it names remote files that are no
// pictures.
var fontFaceRE = regexp.MustCompile(`(?is)@font-face\s*\{[^}]*\}`)

type normalizedLine struct {
	value    string
	original int
}

// threadCards collects what the cards above the one being drawn already show, so
// a quote can be checked against it. Comparing means normalizing a whole body,
// and every later card asks again, so each card is normalized once and only if a
// quote below it asks.
type threadCards struct {
	texts []string
	cards []*threadCard
}

type threadCard struct {
	html, text string
	contents   []string
	normalized bool
}

// add records the full body of one drawn card. Both parts count: a client quotes
// the one it rendered, and the two are often worded or wrapped differently.
func (t *threadCards) add(bodyHTML, bodyText string) {
	t.texts = append(t.texts, bodyText)
	t.cards = append(t.cards, &threadCard{html: bodyHTML, text: bodyText})
}

func (c *threadCard) quoteContents() []string {
	if !c.normalized {
		c.normalized = true
		c.contents = append(c.contents, normalizedQuoteContent(c.text))
		if strings.TrimSpace(c.html) != "" {
			c.contents = append(c.contents, normalizedQuoteContent(visibleTextFromHTML(c.html)))
		}
		c.html, c.text = "", ""
	}
	return c.contents
}

// shows reports whether an earlier card already carries all of a quote.
func (t *threadCards) shows(quote string) bool {
	content := normalizedQuoteContent(quote)
	if content == "" {
		return false
	}
	// The card just above is the one usually quoted.
	for i := len(t.cards) - 1; i >= 0; i-- {
		for _, previous := range t.cards[i].quoteContents() {
			if strings.Contains(previous, content) {
				return true
			}
		}
	}
	return false
}

// clip folds quotes only when their content is already available in an earlier
// card. A quote marker alone does not prove the reader has the original message:
// Outlook forwards use the same boundary as replies, and a reply can quote mail
// this account never received.
func (t *threadCards) clip(bodyHTML, bodyText string) (string, string, bool) {
	displayHTML, displayText, hidden := candidateClippedEmailBody(bodyHTML, bodyText, t.texts)
	if !hidden {
		return bodyHTML, bodyText, false
	}
	var omitted []string
	if displayHTML != "" {
		source := strings.TrimSpace(strings.ReplaceAll(bodyHTML, "\x00", ""))
		if !strings.HasPrefix(source, displayHTML) {
			return bodyHTML, bodyText, false
		}
		quote := visibleTextFromHTML(source[len(displayHTML):])
		if strings.TrimSpace(quote) == "" {
			return bodyHTML, bodyText, false
		}
		omitted = []string{quote}
	} else {
		start := strings.Index(bodyText, displayText)
		if start < 0 || displayText == "" {
			return bodyHTML, bodyText, false
		}
		omitted = []string{bodyText[:start], bodyText[start+len(displayText):]}
	}
	for _, quote := range omitted {
		if strings.TrimSpace(quote) != "" && !t.shows(quote) {
			return bodyHTML, bodyText, false
		}
	}
	return displayHTML, displayText, true
}

// normalizedQuoteContent reduces a body to its words and leaves out the lines a
// mail client adds around a quote, which the original does not contain.
func normalizedQuoteContent(body string) string {
	lines := splitBodyLines(body)
	for i := range lines {
		lines[i] = normalizeBodyLine(lines[i])
	}
	content := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if isQuoteIntroductionLine(line) || isDividerLine(line) || quoteMarkerNames[strings.Trim(line, "-_: ")] {
			continue
		}
		if end := quotedHeaderBlockEnd(lines, i); end > i {
			i = end - 1
			continue
		}
		// Plain-text clients often wrap the date and sender onto separate lines.
		if strings.HasPrefix(line, "on ") || strings.HasPrefix(line, "am ") {
			attribution := line
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				attribution += " " + lines[j]
				if isQuoteIntroductionLine(attribution) {
					i = j
					line = ""
					break
				}
			}
		}
		content = append(content, line)
	}
	return strings.Join(strings.Fields(strings.Join(content, " ")), " ")
}

var quoteMarkerNames = map[string]bool{
	"forwarded message":                     true,
	"begin forwarded message":               true,
	"original message":                      true,
	"weitergeleitete nachricht":             true,
	"anfang der weitergeleiteten nachricht": true,
	"ursprüngliche nachricht":               true,
	"originalnachricht":                     true,
}

// isQuoteIntroductionLine recognises the line a client writes above a quote, in
// English and in German ("Am 3. Nov. 2026 um 10:12 schrieb Alice:"). A German
// one has to be the whole line: "schrieb" is an ordinary word in a sentence.
func isQuoteIntroductionLine(line string) bool {
	if isReplyAttributionLine(line) {
		return true
	}
	return strings.HasPrefix(line, "am ") && strings.HasSuffix(line, ":") &&
		strings.Contains(line, " schrieb ") && len([]rune(line)) <= 300
}

var quotedHeaderNames = []string{
	"from:", "sent:", "date:", "to:", "cc:", "subject:",
	"von:", "gesendet:", "datum:", "an:", "betreff:",
}

// quotedHeaderBlockEnd returns the line after the header lines of a quoted mail
// starting at start, or start when there are none. A single one is a line of
// text that happens to begin with such a word.
func quotedHeaderBlockEnd(lines []string, start int) int {
	end, found := start, 0
	for end < len(lines) {
		header := false
		for _, name := range quotedHeaderNames {
			if strings.HasPrefix(lines[end], name) {
				header = true
				break
			}
		}
		if !header {
			break
		}
		found++
		end++
	}
	if found < 2 {
		return start
	}
	return end
}

// Find conventional quote boundaries before checking whether the hidden text
// really duplicates a previous message.
func candidateClippedEmailBody(bodyHTML, bodyText string, previousBodies []string) (string, string, bool) {
	displayText, textHidden := clipTextQuote(bodyText, previousBodies)
	displayHTML, htmlHidden := clipHTMLQuote(bodyHTML)
	if strings.TrimSpace(bodyHTML) == "" {
		return "", displayText, textHidden
	}
	if htmlHidden {
		if preferTextOverClippedHTML(displayHTML, displayText) {
			return "", displayText, textHidden
		}
		return displayHTML, displayText, true
	}
	if textHidden {
		if htmlContainsForwardedMessage(strings.ToLower(bodyHTML)) {
			return bodyHTML, displayText, false
		}
		return "", displayText, true
	}
	return bodyHTML, bodyText, false
}

// hasRemoteImages says whether a body asks for remote pictures, which is what
// the reader is offered to load. It asks the code that finds them for loading,
// so a picture cannot be held back without anybody being told. A body nested too
// deeply to be read is offered as soon as it names an address: that is a long
// thread, and the newest message in it is shown and loaded on its own.
func hasRemoteImages(bodyHTML string) bool {
	bodyHTML = fontFaceRE.ReplaceAllString(bodyHTML, "")
	pictures, err := remoteimages.Extract(bodyHTML)
	if err != nil {
		return containsRemoteRef(bodyHTML)
	}
	return len(pictures) > 0
}

func preferTextOverClippedHTML(displayHTML, displayText string) bool {
	textPreview := cleanSnippetText(displayText, 2000)
	if textPreview == "" {
		return false
	}
	htmlPreview := cleanSnippetText(displayHTML, 2000)
	if htmlPreview == "" {
		return true
	}
	if isAttributionOnlyPreview(htmlPreview) && !isAttributionOnlyPreview(textPreview) {
		return true
	}
	htmlLen := len([]rune(htmlPreview))
	textLen := len([]rune(textPreview))
	return htmlLen <= 180 && textLen >= htmlLen+80
}

func isAttributionOnlyPreview(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	if lower == "" {
		return false
	}
	if isReplyAttributionLine(lower) {
		return true
	}
	return strings.HasSuffix(lower, " wrote:") && len([]rune(lower)) <= 180
}

// clipHTMLQuote finds common HTML quote containers after original content.
// threadCards.clip checks the omitted text before accepting this boundary.
func clipHTMLQuote(bodyHTML string) (string, bool) {
	bodyHTML = strings.ReplaceAll(bodyHTML, "\x00", "")
	if strings.TrimSpace(bodyHTML) == "" {
		return bodyHTML, false
	}
	lower := lowerSameLength(bodyHTML)
	markers := []string{
		`class="gmail_quote`,
		`class='gmail_quote`,
		`class="gmail_attr`,
		`class='gmail_attr`,
		`class="yahoo_quoted`,
		`class='yahoo_quoted`,
		`id="yahoo_quoted`,
		`id='yahoo_quoted`,
		`class="moz-cite-prefix`,
		`class='moz-cite-prefix`,
		`type="cite"`,
		`type='cite'`,
		`<blockquote`,
		`-----original message-----`,
	}
	best := -1
	for _, marker := range markers {
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		cut := idx
		if strings.Contains(marker, "class=") || strings.Contains(marker, "id=") || strings.Contains(marker, "type=") {
			if tagStart := strings.LastIndex(lower[:idx], "<"); tagStart >= 0 {
				cut = tagStart
			}
		}
		if !hasSubstantialPrefix(bodyHTML[:cut]) {
			continue
		}
		if best < 0 || cut < best {
			best = cut
		}
	}
	if best < 0 {
		return bodyHTML, false
	}
	return strings.TrimSpace(bodyHTML[:best]), true
}

// lowerSameLength lowercases text so that every offset in the result is the same
// place in the original. strings.ToLower does not promise that: a few letters,
// such as U+023A, take another number of bytes in lower case. Those stay as they
// are, and so do bytes that are no UTF-8.
func lowerSameLength(text string) string {
	out := []byte(text)
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		if lower := unicode.ToLower(r); lower != r && utf8.RuneLen(lower) == size {
			utf8.EncodeRune(out[i:i+size], lower)
		}
		i += size
	}
	return string(out)
}

func htmlContainsForwardedMessage(lowerHTML string) bool {
	return strings.Contains(lowerHTML, "forwarded message") || strings.Contains(lowerHTML, "begin forwarded message")
}

// clipTextQuote combines rule-based quote markers with adaptive previous-body
// matching. The adaptive pass catches replies where clients inline old content
// without a standard quote container.
func clipTextQuote(bodyText string, previousBodies []string) (string, bool) {
	lines := splitBodyLines(bodyText)
	if len(lines) == 0 {
		return bodyText, false
	}
	hidden := false
	if cut := leadingQuoteCutLine(lines); cut > 0 {
		remaining := trimEmptyLines(lines[cut:])
		if hasSubstantialLines(remaining) {
			lines = remaining
			hidden = true
		}
	}
	cut := standardQuoteCutLine(lines)
	if adaptive := adaptiveQuoteCutLine(lines, previousBodies); adaptive >= 0 && (cut < 0 || adaptive < cut) {
		cut = adaptive
	}
	if cut < 0 {
		if hidden {
			return strings.TrimSpace(strings.Join(lines, "\n")), true
		}
		return bodyText, false
	}
	return strings.TrimSpace(strings.Join(lines[:cut], "\n")), true
}

func leadingQuoteCutLine(lines []string) int {
	start := firstContentLine(lines)
	if start < 0 {
		return -1
	}
	trimmed := strings.TrimSpace(lines[start])
	lower := strings.ToLower(trimmed)
	switch {
	case isReplyAttributionLine(lower):
		return consumeLeadingReplyQuote(lines, start+1)
	case strings.HasPrefix(trimmed, ">") && quoteBlockFollows(lines, start):
		return consumeQuoteBlock(lines, start)
	default:
		return -1
	}
}

func firstContentLine(lines []string) int {
	for i, line := range lines {
		if strings.TrimSpace(line) != "" {
			return i
		}
	}
	return -1
}

func isReplyAttributionLine(lower string) bool {
	return strings.Contains(lower, " wrote:") && (strings.HasPrefix(lower, "on ") || strings.Contains(lower, "@"))
}

func consumeLeadingReplyQuote(lines []string, start int) int {
	i := start
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	if i >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i]), ">") {
		return -1
	}
	return consumeQuoteBlock(lines, i)
}

func consumeQuoteBlock(lines []string, start int) int {
	i := start
	sawQuoted := false
	for i < len(lines) {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			i++
			continue
		}
		if !strings.HasPrefix(trimmed, ">") {
			break
		}
		sawQuoted = true
		i++
	}
	if !sawQuoted {
		return -1
	}
	return i
}

func trimEmptyLines(lines []string) []string {
	start, end := 0, len(lines)
	for start < end && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	return lines[start:end]
}

func hasSubstantialLines(lines []string) bool {
	for _, line := range lines {
		normalized := normalizeBodyLine(line)
		if len([]rune(normalized)) >= 3 {
			return true
		}
	}
	return false
}

func hasSubstantialUnquotedPrefix(lines []string) bool {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ">") {
			continue
		}
		lower := strings.ToLower(trimmed)
		if isReplyAttributionLine(lower) || isForwardedMarkerLine(lower) || isMessageHeaderLine(lower) || isDividerLine(trimmed) {
			continue
		}
		if len([]rune(normalizeBodyLine(line))) >= 3 {
			return true
		}
	}
	return false
}

func isForwardedMarkerLine(lower string) bool {
	return strings.Contains(lower, "forwarded message") || strings.HasPrefix(lower, "begin forwarded message:")
}

func isMessageHeaderLine(lower string) bool {
	return strings.HasPrefix(lower, "from:") || strings.HasPrefix(lower, "sent:") || strings.HasPrefix(lower, "date:") || strings.HasPrefix(lower, "to:") || strings.HasPrefix(lower, "cc:") || strings.HasPrefix(lower, "subject:")
}

func isForwardedHeaderBlock(lines []string, headerIndex int) bool {
	for i := headerIndex - 1; i >= 0; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" {
			continue
		}
		return isForwardedMarkerLine(strings.ToLower(trimmed))
	}
	return false
}

func hasInlineContentAfterReplyQuote(lines []string, markerIndex int) bool {
	end := consumeLeadingReplyQuote(lines, markerIndex+1)
	return end > markerIndex && hasSubstantialUnquotedPrefix(lines[end:])
}

func hasInlineContentAfterQuoteBlock(lines []string, quoteIndex int) bool {
	end := consumeQuoteBlock(lines, quoteIndex)
	return end > quoteIndex && hasSubstantialUnquotedPrefix(lines[end:])
}

// standardQuoteCutLine finds the first conventional reply boundary after visible
// user-authored content, while skipping forwarded-message headers and inline
// comments that appear after quote blocks.
func standardQuoteCutLine(lines []string) int {
	seenContent := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		if !seenContent {
			if !strings.HasPrefix(trimmed, ">") {
				seenContent = true
			}
			continue
		}
		switch {
		case isForwardedMarkerLine(lower):
			continue
		case isReplyAttributionLine(lower):
			if hasSubstantialUnquotedPrefix(lines[:i]) && !hasInlineContentAfterReplyQuote(lines, i) {
				return i
			}
		case strings.Contains(lower, "-----original message-----"):
			if hasSubstantialUnquotedPrefix(lines[:i]) {
				return i
			}
		case strings.HasPrefix(lower, "from:") && headerBlockFollows(lines, i):
			if isForwardedHeaderBlock(lines, i) {
				continue
			}
			if hasSubstantialUnquotedPrefix(lines[:i]) {
				return i
			}
		case strings.HasPrefix(trimmed, ">") && quoteBlockFollows(lines, i):
			if hasSubstantialUnquotedPrefix(lines[:i]) && !hasInlineContentAfterQuoteBlock(lines, i) {
				return i
			}
		case isDividerLine(trimmed) && i+1 < len(lines) && headerBlockFollows(lines, i+1):
			if hasSubstantialUnquotedPrefix(lines[:i]) {
				return i
			}
		}
	}
	return -1
}

// adaptiveQuoteCutLine compares normalized current lines against earlier thread
// bodies and cuts when a repeated suffix is clearly old conversation text.
func adaptiveQuoteCutLine(lines []string, previousBodies []string) int {
	current := normalizedBodyLines(strings.Join(lines, "\n"))
	if len(current) < 2 || len(previousBodies) == 0 {
		return -1
	}
	for curIdx := 1; curIdx < len(current); curIdx++ {
		if !hasVisiblePrefixLines(lines, current[curIdx].original) {
			continue
		}
		for _, previousBody := range previousBodies {
			previous := normalizedBodyLines(previousBody)
			for prevIdx := 0; prevIdx < len(previous); prevIdx++ {
				matches, chars := consecutiveLineMatches(current[curIdx:], previous[prevIdx:])
				if (matches >= 3 && chars >= 80) || (matches >= 1 && chars >= 220) {
					endLine := current[curIdx+matches-1].original + 1
					if hasSubstantialUnquotedPrefix(lines[endLine:]) {
						continue
					}
					return current[curIdx].original
				}
			}
		}
	}
	return -1
}

func consecutiveLineMatches(current, previous []normalizedLine) (int, int) {
	matches, chars := 0, 0
	for matches < len(current) && matches < len(previous) {
		if current[matches].value != previous[matches].value {
			break
		}
		matches++
		chars += len(current[matches-1].value)
	}
	return matches, chars
}

func normalizedBodyLines(body string) []normalizedLine {
	lines := splitBodyLines(body)
	out := make([]normalizedLine, 0, len(lines))
	for i, line := range lines {
		value := normalizeBodyLine(line)
		if value == "" {
			continue
		}
		out = append(out, normalizedLine{value: value, original: i})
	}
	return out
}

func normalizeBodyLine(line string) string {
	line = strings.TrimSpace(line)
	for strings.HasPrefix(line, ">") {
		line = strings.TrimSpace(strings.TrimPrefix(line, ">"))
	}
	if line == "" {
		return ""
	}
	var b strings.Builder
	lastSpace := false
	for _, r := range strings.ToLower(line) {
		if unicode.IsSpace(r) {
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
			continue
		}
		b.WriteRune(r)
		lastSpace = false
	}
	return strings.TrimSpace(b.String())
}

func splitBodyLines(body string) []string {
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	body = strings.TrimRight(body, "\n")
	if body == "" {
		return nil
	}
	return strings.Split(body, "\n")
}

func quoteBlockFollows(lines []string, start int) bool {
	count, chars := 0, 0
	for i := start; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, ">") {
			break
		}
		count++
		chars += len(line)
	}
	return count >= 2 || chars >= 80
}

func headerBlockFollows(lines []string, start int) bool {
	found := 0
	for i := start; i < len(lines) && i < start+8; i++ {
		lower := strings.ToLower(strings.TrimSpace(lines[i]))
		switch {
		case strings.HasPrefix(lower, "from:"):
			found++
		case strings.HasPrefix(lower, "sent:"):
			found++
		case strings.HasPrefix(lower, "date:"):
			found++
		case strings.HasPrefix(lower, "to:"):
			found++
		case strings.HasPrefix(lower, "cc:"):
			found++
		case strings.HasPrefix(lower, "subject:"):
			found++
		}
	}
	return found >= 2
}

func isDividerLine(line string) bool {
	if len(line) < 8 {
		return false
	}
	for _, r := range line {
		if r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func hasSubstantialPrefix(htmlFragment string) bool {
	return len([]rune(stripHTMLTags(htmlFragment))) >= 20
}

func stripHTMLTags(value string) string {
	var b strings.Builder
	inTag := false
	lastSpace := false
	for _, r := range value {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case inTag:
			continue
		case unicode.IsSpace(r):
			if !lastSpace {
				b.WriteByte(' ')
				lastSpace = true
			}
		default:
			b.WriteRune(r)
			lastSpace = false
		}
	}
	return strings.TrimSpace(b.String())
}

func hasVisiblePrefixLines(lines []string, before int) bool {
	chars := 0
	for i := 0; i < before && i < len(lines); i++ {
		chars += len(strings.TrimSpace(lines[i]))
		if chars >= 20 {
			return true
		}
	}
	return false
}
