// File overview: Whether the From domain of a message was proven to the server
// that received it. The thread view shows a brand's logo only then.

package web

import (
	"context"
	"net/mail"
	"strings"

	"rolltop/backend/mailparse"
)

// authservAliases names mail hosts whose servers sign their results under
// another site than the one their users connect to.
var authservAliases = map[string]string{
	"gmail.com":      "google.com",
	"googlemail.com": "google.com",
	"office365.com":  "outlook.com",
}

// senderDomainVerified reports whether the receiving server found the message
// passing DMARC. Anybody can write an Authentication-Results header into their
// own mail, so a result counts only under the name of the server the account is
// read from, and only above the first header of anybody else: a receiving
// server adds its own on top and removes copies in its name. No answer means
// not verified, which costs a logo and nothing else.
func senderDomainVerified(header mail.Header, imapHost string) bool {
	site := mailparse.RegisteredSite(strings.ToLower(strings.TrimSpace(imapHost)))
	if site == "" {
		return false
	}
	if alias := authservAliases[site]; alias != "" {
		site = alias
	}
	for _, value := range messageHeaderValues(header, "Authentication-Results") {
		value = limitSecurityString(value, maxAuthenticationHeaderBytes)
		if !authservMatches(value, site) {
			return false
		}
		// Microsoft names no server and starts with the first result.
		if !strings.Contains(value, ";") {
			continue
		}
		for _, clause := range strings.Split(value, ";") {
			match := authenticationResultClauseRE.FindStringSubmatch(strings.TrimSpace(clause))
			if len(match) == 3 && strings.EqualFold(match[1], "dmarc") {
				return strings.EqualFold(match[2], "pass")
			}
		}
	}
	return false
}

func authservMatches(value, site string) bool {
	name, _, _ := strings.Cut(value, ";")
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return false
	}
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
