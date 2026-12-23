// File overview: The one DMARC answer that needs no proof of who wrote it.
package mailparse

import (
	"net/mail"
	"regexp"
	"strings"
)

// maxAuthenticationResultsBytes bounds what is read of one header value.
const maxAuthenticationResultsBytes = 16 * 1024

var dmarcFailRE = regexp.MustCompile(`(?i)^\s*dmarc[\t ]*=[\t ]*fail(?:[\t (]|$)`)

// DMARCFailed reports whether any server on the way in said the message does
// not come from its From domain. Like SpamVerdict it reads only the answer that
// takes something away, which is what makes a header anybody can write safe to
// read: a sender forging it only discredits their own mail.
func DMARCFailed(header mail.Header) bool {
	for _, value := range header["Authentication-Results"] {
		if len(value) > maxAuthenticationResultsBytes {
			value = value[:maxAuthenticationResultsBytes]
		}
		for _, clause := range strings.Split(value, ";") {
			if dmarcFailRE.MatchString(clause) {
				return true
			}
		}
	}
	return false
}
