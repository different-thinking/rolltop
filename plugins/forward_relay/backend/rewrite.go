// File overview: Turns a received message into the copy a relay rule sends on.
//
// The copy is the original message, byte for byte below its header, with the
// sender replaced -- what procmail's `formail -i "From: ..."` followed by `!`
// did. Nothing about the body is re-encoded, so an invoice PDF reaches the
// recipient exactly as it arrived.

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"mime"
	"net/mail"
	"net/textproto"
	"strings"
	"time"

	"rolltop/backend/mailparse"
	"rolltop/backend/plugins"
	"rolltop/backend/smtpclient"
)

// relayHeader carries the rule's token on every copy it sends. A message that
// carries this rule's token is one the rule sent itself -- a forward address
// that leads back into the watched mailbox, or a report about a copy -- and is
// never sent again.
const relayHeader = "X-Rolltop-Relay"

// maxMessageIDBytes bounds the Message-ID the ledger stores. A real one is far
// shorter and is stored as written; a longer field (folded comments can make
// one any length) is stored as a digest of the whole value, so two fields that
// share a long prefix still compare as two messages.
const maxMessageIDBytes = 998

func ledgerMessageID(value string) string {
	if len(value) <= maxMessageIDBytes {
		return value
	}
	sum := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// droppedHeaders are removed from the copy rather than carried over.
//
//   - Return-Path and Delivered-To describe the delivery into the watched
//     mailbox. A receiving server writes its own, and a stale Delivered-To is
//     what Postfix reads as a mail loop when the forward address lives on the
//     same host.
//   - DKIM and ARC signatures cover the From header this copy replaces, so they
//     no longer verify; a broken signature counts against the copy at some
//     receivers and vouches for nothing at any of them.
var droppedHeaders = map[string]bool{
	"Return-Path":                true,
	"Delivered-To":               true,
	"Dkim-Signature":             true,
	"Arc-Seal":                   true,
	"Arc-Message-Signature":      true,
	"Arc-Authentication-Results": true,
}

// renamedHeaders keep what the original said under a name no client reads as
// the sender, the way formail keeps the old value as Old-From.
var renamedHeaders = map[string]string{
	"From":   "X-Original-From",
	"Sender": "X-Original-Sender",
}

// headerField is one header field as it appears in the message, continuation
// lines included, so a field that is carried over is carried over unchanged.
type headerField struct {
	name string // canonical form, for comparisons
	raw  []byte // the field's lines, including their line endings
}

// sourceSummary is what the history records about a message: enough for the
// reader to recognise it, and the Message-ID that recovery deduplicates on.
type sourceSummary struct {
	MessageID string
	From      string
	Subject   string
}

var errNoHeader = errors.New("message has no header")

// splitMessage separates the header block from the body. The body keeps its
// leading blank line so that joining the two again reproduces the message.
func splitMessage(raw []byte) (header, body []byte, newline string, err error) {
	newline = "\r\n"
	if i := bytes.IndexByte(raw, '\n'); i >= 0 && (i == 0 || raw[i-1] != '\r') {
		newline = "\n"
	}
	sep := []byte(newline + newline)
	if bytes.HasPrefix(raw, []byte(newline)) {
		return nil, nil, newline, errNoHeader
	}
	if i := bytes.Index(raw, sep); i >= 0 {
		return raw[:i+len(newline)], raw[i+len(newline):], newline, nil
	}
	// A message that is all header, with no blank line and no body.
	header = raw
	if !bytes.HasSuffix(header, []byte(newline)) {
		header = append(append([]byte(nil), header...), newline...)
	}
	return header, nil, newline, nil
}

// parseHeaderFields splits a header block into fields. A line that does not
// start a field and does not continue one is kept with the field before it,
// because dropping bytes from a message we are only meant to re-address is
// worse than carrying a malformed line along.
func parseHeaderFields(header []byte) ([]headerField, error) {
	var fields []headerField
	for len(header) > 0 {
		end := bytes.IndexByte(header, '\n')
		if end < 0 {
			end = len(header) - 1
		}
		line := header[:end+1]
		header = header[end+1:]
		if line[0] == ' ' || line[0] == '\t' || bytes.IndexByte(line, ':') <= 0 {
			if len(fields) == 0 {
				return nil, errNoHeader
			}
			last := &fields[len(fields)-1]
			last.raw = append(last.raw, line...)
			continue
		}
		name := string(bytes.TrimSpace(line[:bytes.IndexByte(line, ':')]))
		fields = append(fields, headerField{
			name: textproto.CanonicalMIMEHeaderKey(name),
			raw:  append([]byte(nil), line...),
		})
	}
	if len(fields) == 0 {
		return nil, errNoHeader
	}
	return fields, nil
}

// fieldValue is the unfolded value of one field.
func fieldValue(field headerField) string {
	raw := string(field.raw)
	if i := strings.IndexByte(raw, ':'); i >= 0 {
		raw = raw[i+1:]
	}
	raw = strings.NewReplacer("\r\n ", " ", "\r\n\t", " ", "\n ", " ", "\n\t", " ").Replace(raw)
	return strings.TrimSpace(raw)
}

// renameField rewrites the field name and keeps the value bytes as they were.
func renameField(field headerField, name string) []byte {
	raw := field.raw
	colon := bytes.IndexByte(raw, ':')
	out := make([]byte, 0, len(name)+len(raw)-colon)
	out = append(out, name...)
	return append(out, raw[colon:]...)
}

// relayedCopy builds the message a rule sends: the original with its sender
// replaced by from, the rule's token added, and the delivery headers of the
// watched mailbox removed. A non-empty skip says why the original must not be
// sent on at all (skipReason), in which case nothing is built.
func relayedCopy(raw []byte, from, token string, now time.Time) (out []byte, summary sourceSummary, skip string, err error) {
	header, body, newline, err := splitMessage(raw)
	if err != nil {
		return nil, sourceSummary{}, "", err
	}
	fields, err := parseHeaderFields(header)
	if err != nil {
		return nil, sourceSummary{}, "", err
	}
	summary = summarize(fields)
	if skip = skipReason(raw, fields, token); skip != "" {
		return nil, summary, skip, nil
	}
	hasDate, hasMessageID := false, false
	var kept bytes.Buffer
	for _, field := range fields {
		switch {
		case droppedHeaders[field.name]:
		case renamedHeaders[field.name] != "":
			kept.Write(renameField(field, renamedHeaders[field.name]))
		default:
			switch field.name {
			case "Date":
				hasDate = true
			case "Message-Id":
				if fieldValue(field) == "" {
					// An empty Message-ID names nothing; the copy gets one
					// of its own below rather than carrying two.
					continue
				}
				hasMessageID = true
			}
			kept.Write(field.raw)
		}
	}
	var b bytes.Buffer
	b.Grow(len(raw) + 256)
	b.WriteString("From: " + from + newline)
	b.WriteString(relayHeader + ": " + token + newline)
	if !hasMessageID {
		b.WriteString("Message-ID: " + smtpclient.NewMessageID(fromAddressOnly(from)) + newline)
	}
	if !hasDate {
		b.WriteString("Date: " + now.Format(time.RFC1123Z) + newline)
	}
	b.Write(kept.Bytes())
	if body == nil {
		b.WriteString(newline)
	} else {
		b.Write(body)
	}
	return b.Bytes(), summary, "", nil
}

// Reasons a message is recorded as skipped rather than sent on.
const (
	skipOwnCopy = "This rule sent this message itself, or it answers a copy the rule sent; forwarding it would loop."
	skipBounce  = "A delivery report or automatic reply is not forwarded, so a refusal cannot bounce back and forth."
	skipSpam    = "The mail server marked this message as spam. Spam is not sent on under your sender address."
	skipNotice  = "This is Rolltop's own notice to you. It reports on your rules and is not sent on."
)

// skipReason says why a message must not be relayed, or "" when it may be.
//
//   - Anything that carries the rule's token, in its header or anywhere below
//     it, is the rule's own copy or a reply quoting one: a delivery report
//     carries the refused copy's header in its body. The token is random, so
//     finding it is never a coincidence.
//   - A delivery report or an automatic reply is never forwarded. The copy's
//     envelope sender is the From address; where that address delivers back
//     into the watched mailbox, forwarding the reply would answer it again.
//   - Mail the receiving server marked as spam is not sent on: the copy goes
//     out under the reader's own sender, which the recipient trusts. Only a
//     "yes" is read (mailparse.SpamVerdict), so a forged header can keep mail
//     back but never push it through.
//   - Rolltop's own notice to the reader is not sent on. It lands in their
//     primary inbox, which may be the very folder a rule watches, and it
//     names the subjects, senders and errors of what failed.
func skipReason(raw []byte, fields []headerField, token string) string {
	if token != "" && bytes.Contains(raw, []byte(token)) {
		return skipOwnCopy
	}
	header := make(mail.Header, len(fields))
	for _, field := range fields {
		header[field.name] = append(header[field.name], fieldValue(field))
	}
	if strings.TrimSpace(header.Get("Return-Path")) == "<>" {
		return skipBounce
	}
	contentType := strings.ToLower(header.Get("Content-Type"))
	if strings.Contains(contentType, "multipart/report") && strings.Contains(contentType, "delivery-status") {
		return skipBounce
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(header.Get("Auto-Submitted"))), "auto-replied") {
		return skipBounce
	}
	if mailparse.SpamVerdict(header) {
		return skipSpam
	}
	if strings.TrimSpace(header.Get(plugins.UserNoticeHeader)) != "" {
		return skipNotice
	}
	return ""
}

// summarizeMessage reads what the history records from the header alone.
func summarizeMessage(raw []byte) sourceSummary {
	header, _, _, err := splitMessage(raw)
	if err != nil {
		return sourceSummary{}
	}
	fields, err := parseHeaderFields(header)
	if err != nil {
		return sourceSummary{}
	}
	return summarize(fields)
}

func summarize(fields []headerField) sourceSummary {
	var out sourceSummary
	decoder := mime.WordDecoder{}
	decode := func(value string) string {
		if decoded, err := decoder.DecodeHeader(value); err == nil {
			value = decoded
		}
		return truncate(value, 300)
	}
	for _, field := range fields {
		switch field.name {
		case "Message-Id":
			if out.MessageID == "" {
				// Never cut: recovery after a renumbering compares it, and
				// two IDs sharing a long prefix are two messages.
				out.MessageID = ledgerMessageID(mailparse.SanitizeText(fieldValue(field)))
			}
		case "From":
			if out.From == "" {
				out.From = decode(fieldValue(field))
			}
		case "Subject":
			if out.Subject == "" {
				out.Subject = decode(fieldValue(field))
			}
		}
	}
	return out
}

// formatFrom renders the configured sender the way a header has to carry it:
// a display name is encoded when it is not plain ASCII.
func formatFrom(name, address string) string {
	name = strings.TrimSpace(name)
	address = strings.TrimSpace(address)
	if name == "" {
		return address
	}
	return (&mail.Address{Name: name, Address: address}).String()
}

func fromAddressOnly(value string) string {
	if addr, err := mail.ParseAddress(value); err == nil {
		return addr.Address
	}
	return value
}

// truncate bounds a text for the ledger. What a mail server answers comes in
// whatever encoding it uses, and the database takes only UTF-8.
func truncate(value string, limit int) string {
	value = mailparse.SanitizeText(value)
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8Start(value[cut]) {
		cut--
	}
	return value[:cut]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }
