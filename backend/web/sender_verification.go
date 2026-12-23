// File overview: Whether the From domain of a message was proven to the server
// that received it. The thread view shows a brand's logo only then.

package web

import (
	"context"
	"net/mail"
	"regexp"
	"strings"

	"rolltop/backend/mailparse"
)

// stampingHosts are the mail hosts known to write their own DMARC result into
// every message they receive, under the site their servers sign it with. Any
// other host may add none, and then the only result in its name is one the
// sender wrote, so mail from those counts as unverified whatever it says.
var stampingHosts = map[string]string{
	"gmail.com":           "google.com",
	"googlemail.com":      "google.com",
	"google.com":          "google.com",
	"office365.com":       "outlook.com",
	"outlook.com":         "outlook.com",
	"yahoo.com":           "yahoo.com",
	"icloud.com":          "icloud.com",
	"me.com":              "icloud.com",
	"fastmail.com":        "messagingengine.com",
	"messagingengine.com": "messagingengine.com",
}

var (
	dmarcMentionRE = regexp.MustCompile(`(?i)dmarc[\t ]*=`)
	headerFromRE   = regexp.MustCompile(`(?i)(?:^|\s)header\.from[\t ]*=[\t ]*(\S+)`)
)

// senderDomainVerified reports whether the receiving server found the message
// passing DMARC for the domain of sender, which is the address the reader is
// shown. Anybody can write an Authentication-Results header into their own mail,
// so a result counts only under the name of the server the account is read from,
// and only above the first header of anybody else: a receiving server adds its
// own on top and removes copies in its name. Every mention of a DMARC result in
// those headers has to be a pass for that domain, because servers quote what the
// sender said in them. No answer means not verified, which costs a logo and
// nothing else.
func senderDomainVerified(header mail.Header, imapHost, sender string) bool {
	site := stampingHosts[mailparse.RegisteredSite(strings.ToLower(strings.TrimSpace(imapHost)))]
	domain := brandDomain(senderDomainFromEmail(senderEmail(sender)))
	if site == "" || domain == "" {
		return false
	}
	mentions, passes := 0, 0
	for _, value := range messageHeaderValues(header, "Authentication-Results") {
		if len(value) > maxAuthenticationHeaderBytes || !authservMatches(value, site) {
			break
		}
		mentions += len(dmarcMentionRE.FindAllString(value, -1))
		for _, clause := range authenticationClauses(value) {
			if dmarcPassFor(clause, domain) {
				passes++
			}
		}
	}
	return passes > 0 && passes == mentions
}

func dmarcPassFor(clause, domain string) bool {
	match := authenticationResultClauseRE.FindStringSubmatch(clause)
	if len(match) != 3 || !strings.EqualFold(match[1], "dmarc") || !strings.EqualFold(match[2], "pass") {
		return false
	}
	from := headerFromRE.FindAllStringSubmatch(clause, -1)
	return len(from) == 1 && brandDomain(from[0][1]) == domain
}

// authenticationClauses splits an Authentication-Results value at the semicolons
// that separate results. Comments and quoted strings are left out: servers
// repeat there what the sender told them, semicolons included.
func authenticationClauses(value string) []string {
	var clauses []string
	var clause strings.Builder
	depth, quoted := 0, false
	for i := 0; i < len(value); i++ {
		switch b := value[i]; {
		case b == '\\' && (quoted || depth > 0):
			i++
		case quoted:
			quoted = b != '"'
		case b == '(':
			depth++
			clause.WriteByte(' ')
		case depth > 0:
			if b == ')' {
				depth--
			}
		case b == '"':
			quoted = true
		case b == ';':
			clauses = append(clauses, strings.TrimSpace(clause.String()))
			clause.Reset()
		default:
			clause.WriteByte(b)
		}
	}
	return append(clauses, strings.TrimSpace(clause.String()))
}

func authservMatches(value, site string) bool {
	name, _, _ := strings.Cut(value, ";")
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return false
	}
	// Microsoft names no server and starts with the first result.
	if strings.Contains(fields[0], "=") {
		return site == "outlook.com"
	}
	host := strings.ToLower(strings.Trim(fields[0], `".`))
	return host == site || strings.HasSuffix(host, "."+site)
}

// imapHosts maps the reader's accounts to the servers they are read from.
func (s *Server) imapHosts(ctx context.Context, userID int64) (map[int64]string, error) {
	accounts, err := s.store.ListMailAccountsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	hosts := make(map[int64]string, len(accounts))
	for _, account := range accounts {
		hosts[account.ID] = account.Host
	}
	return hosts, nil
}
