// File overview: OAuth clients that registered themselves with the Mail MCP server.

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"strings"
	"unicode"

	"rolltop/backend/plugins"
)

const (
	clientIDPrefix = "mail-mcp-"
	// maxRegistrationBytes bounds what an anonymous caller may send, and
	// maxClientBytes what of it a client id may carry: the id is part of an
	// indexed column, which PostgreSQL limits to a third of a page.
	maxRegistrationBytes = 16 << 10
	maxClientBytes       = 1400
	maxClientNameRunes   = 60
)

// registeredClient is what a client said about itself when it registered.
//
// Registration is open to anybody, as MCP clients expect, so nothing of it is
// stored: the client id carries it under the server's own signature. That is
// what ties an authorization to the return addresses the client named, without
// a table a stranger could fill.
type registeredClient struct {
	Name         string   `json:"n"`
	RedirectURIs []string `json:"r"`
}

func (c registeredClient) id(host plugins.APIHost) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	if len(raw) > maxClientBytes {
		return "", errors.New("client registration is too long")
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	return clientIDPrefix + payload + "." + signClient(host, payload), nil
}

func registeredClientFromID(host plugins.APIHost, id string) (registeredClient, bool) {
	rest, ok := strings.CutPrefix(id, clientIDPrefix)
	if !ok {
		return registeredClient{}, false
	}
	payload, signature, ok := strings.Cut(rest, ".")
	if !ok || !hmac.Equal([]byte(signClient(host, payload)), []byte(signature)) {
		return registeredClient{}, false
	}
	return decodeClient(payload)
}

// clientNameFromID names a client in the reader's list of connections. It does
// not check the signature: the list also holds ids from before ids were signed.
func clientNameFromID(id string) string {
	payload, _, _ := strings.Cut(strings.TrimPrefix(id, clientIDPrefix), ".")
	if client, ok := decodeClient(payload); ok {
		return clientDisplayName(client.Name)
	}
	return ""
}

func decodeClient(payload string) (registeredClient, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return registeredClient{}, false
	}
	var client registeredClient
	if err := json.Unmarshal(raw, &client); err != nil {
		return registeredClient{}, false
	}
	return client, true
}

func signClient(host plugins.APIHost, payload string) string {
	mac := hmac.New(sha256.New, consentSigningKey(host))
	mac.Write([]byte("client\n" + payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// redirect returns the parsed return address when it is one the client named.
func (c registeredClient) redirect(raw string) (*url.URL, bool) {
	parsed, ok := parseRedirectURI(raw)
	if !ok {
		return nil, false
	}
	for _, registered := range c.RedirectURIs {
		if registered == raw || sameLoopbackRedirect(registered, *parsed) {
			return parsed, true
		}
	}
	return nil, false
}

// sameLoopbackRedirect lets a client on the reader's own computer listen on
// another port than the one it registered: it takes whichever is free when it
// starts (RFC 8252, section 7.3).
func sameLoopbackRedirect(registered string, requested url.URL) bool {
	want, ok := parseRedirectURI(registered)
	if !ok || !loopbackHost(want.Hostname()) || want.Hostname() != requested.Hostname() {
		return false
	}
	want.Host, requested.Host = "", ""
	return want.String() == requested.String()
}

// parseRedirectURI accepts https, plain http to the reader's own computer, and
// an app's own scheme. The code travels in this address, so it may not cross a
// network in clear.
func parseRedirectURI(raw string) (*url.URL, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Fragment != "" {
		return nil, false
	}
	if parsed.Host == "" {
		// com.example.app:/callback, the form RFC 8252 (section 7.1) gives an
		// app's own scheme: a domain name the other way round, so it has a dot,
		// and no scheme a browser acts on itself does.
		return parsed, strings.Contains(parsed.Scheme, ".") && strings.HasPrefix(parsed.Path, "/")
	}
	switch parsed.Scheme {
	case "", "javascript", "data", "vbscript", "file", "blob":
		return nil, false
	case "http":
		return parsed, loopbackHost(parsed.Hostname())
	}
	return parsed, true
}

func loopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

// clientDisplayName is the name a client gave itself, cut to one short line of
// printable text: it is shown on the page that asks for consent.
func clientDisplayName(name string) string {
	name = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, name)), " ")
	if runes := []rune(name); len(runes) > maxClientNameRunes {
		name = string(runes[:maxClientNameRunes]) + "…"
	}
	return firstNonEmpty(name, "Unnamed app")
}
