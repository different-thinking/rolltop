// File overview: The spam verdict a receiving server wrote into a message's
// headers, read as one yes/no.
package mailparse

import (
	"net/mail"
	"strings"
)

// SpamVerdict reports whether a server on the way in marked the message as
// spam: SpamAssassin's X-Spam-Flag and X-Spam-Status, and the bare X-Spam that
// rspamd and hosted mail (All-Inkl among them) write.
//
// Only a "yes" is read, and that is what makes trusting a header anybody can
// write safe. A sender who forges "X-Spam: Yes" into their own mail only takes
// it out of what Rolltop reads as fact; a forged "No" is never consulted, so
// it cannot vouch for anything. A missing header is no verdict -- most
// providers file spam into a folder instead of labelling it, and the Junk
// folder is answered by role where the mail is read.
func SpamVerdict(header mail.Header) bool {
	if header == nil {
		return false
	}
	for _, value := range header["X-Spam-Flag"] {
		if spamYes(value) {
			return true
		}
	}
	for _, value := range header["X-Spam"] {
		if spamYes(value) {
			return true
		}
	}
	for _, value := range header["X-Spam-Status"] {
		// "Yes, score=9.1 required=5.0 tests=..." -- the verdict is the first
		// word, and the rest is the reasoning behind it.
		word, _, _ := strings.Cut(strings.TrimSpace(value), ",")
		if spamYes(word) {
			return true
		}
	}
	return false
}

func spamYes(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes", "true", "1", "spam":
		return true
	default:
		return false
	}
}
