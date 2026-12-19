package main

import (
	"bytes"
	"net/mail"
	"strings"
	"testing"
	"time"
)

const invoiceMessage = "Return-Path: <billing@vendor.example>\r\n" +
	"Delivered-To: rechnung@different.example\r\n" +
	"DKIM-Signature: v=1; a=rsa-sha256; d=vendor.example;\r\n" +
	"\th=from:to:subject; b=abc\r\n" +
	"From: Vendor Billing\r\n <billing@vendor.example>\r\n" +
	"Sender: bounce@vendor.example\r\n" +
	"To: rechnung@different.example\r\n" +
	"Subject: =?UTF-8?Q?Rechnung_M=C3=A4rz?=\r\n" +
	"Date: Tue, 03 Mar 2026 10:00:00 +0100\r\n" +
	"Message-ID: <inv-42@vendor.example>\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: multipart/mixed; boundary=\"b1\"\r\n" +
	"\r\n" +
	"--b1\r\n" +
	"Content-Type: text/plain\r\n" +
	"\r\n" +
	"Anbei die Rechnung.\r\n" +
	"From: this line is body text, not a header\r\n" +
	"--b1\r\n" +
	"Content-Type: application/pdf; name=\"r.pdf\"\r\n" +
	"Content-Transfer-Encoding: base64\r\n" +
	"\r\n" +
	"JVBERi0xLjQK\r\n" +
	"--b1--\r\n"

func TestRelayedCopyReplacesSenderAndKeepsBodyByteForByte(t *testing.T) {
	out, summary, skip, err := relayedCopy([]byte(invoiceMessage), "rechnung-gw@different.example", "tok1", time.Now())
	if err != nil || skip != "" {
		t.Fatalf("relayedCopy err=%v skip=%q", err, skip)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header.Get("From"); got != "rechnung-gw@different.example" {
		t.Fatalf("From = %q", got)
	}
	if len(msg.Header["From"]) != 1 {
		t.Fatalf("copy carries %d From headers, want exactly one", len(msg.Header["From"]))
	}
	if got := msg.Header.Get("X-Original-From"); !strings.Contains(got, "billing@vendor.example") {
		t.Fatalf("X-Original-From = %q, want the original sender kept", got)
	}
	if got := msg.Header.Get("X-Original-Sender"); got != "bounce@vendor.example" || msg.Header.Get("Sender") != "" {
		t.Fatalf("Sender not renamed: Sender=%q X-Original-Sender=%q", msg.Header.Get("Sender"), got)
	}
	for _, gone := range []string{"Return-Path", "Delivered-To", "Dkim-Signature"} {
		if msg.Header.Get(gone) != "" {
			t.Fatalf("%s survived the rewrite", gone)
		}
	}
	if got := msg.Header.Get(relayHeader); got != "tok1" {
		t.Fatalf("%s = %q", relayHeader, got)
	}
	for _, kept := range []string{"To", "Subject", "Date", "Message-Id", "Content-Type"} {
		if msg.Header.Get(kept) == "" {
			t.Fatalf("%s was lost", kept)
		}
	}
	originalBody := invoiceMessage[strings.Index(invoiceMessage, "\r\n\r\n"):]
	if !bytes.HasSuffix(out, []byte(originalBody)) {
		t.Fatal("the body was not carried over byte for byte")
	}
	if summary.MessageID != "<inv-42@vendor.example>" || summary.Subject != "Rechnung März" ||
		!strings.Contains(summary.From, "billing@vendor.example") {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestRelayedCopyRecognisesItsOwnCopy(t *testing.T) {
	first, _, _, err := relayedCopy([]byte(invoiceMessage), "gw@different.example", "tok1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, skip, err := relayedCopy(first, "gw@different.example", "tok1", time.Now()); err != nil || skip != skipOwnCopy {
		t.Fatalf("own copy not recognised: skip=%q err=%v", skip, err)
	}
	// Another rule's copy is ordinary mail to this one, and keeps the first
	// rule's marker beside its own.
	second, _, skip, err := relayedCopy(first, "other@different.example", "tok2", time.Now())
	if err != nil || skip != "" {
		t.Fatalf("another rule's copy refused: skip=%q err=%v", skip, err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(second))
	if err != nil {
		t.Fatal(err)
	}
	if got := msg.Header[relayHeader]; len(got) != 2 {
		t.Fatalf("relay markers = %v, want both rules'", got)
	}
}

func TestRelayedCopySkipsWhatMustNotGoOut(t *testing.T) {
	// A delivery report about a refused copy quotes the copy's header in its
	// body, and the report itself is from the mailer daemon.
	first, _, _, err := relayedCopy([]byte(invoiceMessage), "gw@different.example", "tok1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	report := "From: MAILER-DAEMON@mx.example\r\nTo: gw@different.example\r\nSubject: Undelivered\r\n" +
		"Content-Type: multipart/mixed; boundary=r\r\n\r\n--r\r\nContent-Type: message/rfc822\r\n\r\n" +
		string(first) + "\r\n--r--\r\n"
	cases := map[string]struct {
		raw  string
		want string
	}{
		"report quoting the copy": {report, skipOwnCopy},
		"null sender":             {"Return-Path: <>\r\nFrom: a@b.example\r\nSubject: x\r\n\r\nbody", skipBounce},
		"delivery status":         {"From: postmaster@b.example\r\nContent-Type: multipart/report; report-type=delivery-status; boundary=x\r\n\r\n--x--\r\n", skipBounce},
		"auto reply":              {"From: a@b.example\r\nAuto-Submitted: auto-replied (vacation)\r\nSubject: Out of office\r\n\r\nbody", skipBounce},
		"spam":                    {"From: a@b.example\r\nX-Spam-Flag: YES\r\nSubject: Rechnung\r\n\r\nbody", skipSpam},
		"spam status":             {"From: a@b.example\r\nX-Spam-Status: Yes, score=9.1\r\nSubject: Rechnung\r\n\r\nbody", skipSpam},
		"not spam":                {"From: a@b.example\r\nX-Spam-Flag: NO\r\nSubject: Rechnung\r\n\r\nbody", ""},
		"auto generated":          {"From: a@b.example\r\nAuto-Submitted: auto-generated\r\nSubject: Rechnung\r\n\r\nbody", ""},
		"rolltop notice":          {"From: Rolltop <gw@different.example>\r\nAuto-Submitted: auto-generated\r\nX-Rolltop-Notice: 1\r\nSubject: Forwarding failed\r\n\r\nbody", skipNotice},
	}
	for name, tc := range cases {
		_, _, skip, err := relayedCopy([]byte(tc.raw), "gw@different.example", "tok1", time.Now())
		if err != nil || skip != tc.want {
			t.Errorf("%s: skip=%q err=%v, want %q", name, skip, err, tc.want)
		}
	}
}

func TestRelayedCopyHandlesBareNewlinesAndMissingHeaders(t *testing.T) {
	raw := "From: a@vendor.example\nSubject: hi\n\nbody\n"
	out, summary, _, err := relayedCopy([]byte(raw), formatFrom("Rechnungseingang Müller", "gw@different.example"), "tok-bare-newlines", time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	from, err := msg.Header.AddressList("From")
	if err != nil || len(from) != 1 || from[0].Name != "Rechnungseingang Müller" || from[0].Address != "gw@different.example" {
		t.Fatalf("From = %v err=%v", from, err)
	}
	if msg.Header.Get("Message-Id") == "" || msg.Header.Get("Date") == "" {
		t.Fatal("a copy must carry a Message-ID and a Date even when the original had none")
	}
	if summary.MessageID != "" {
		t.Fatalf("summary invented a Message-ID for the original: %q", summary.MessageID)
	}
	if !bytes.HasSuffix(out, []byte("\n\nbody\n")) {
		t.Fatalf("body changed: %q", out)
	}
}

func TestRelayedCopyRefusesHeaderlessInput(t *testing.T) {
	if _, _, _, err := relayedCopy([]byte("\r\njust a body"), "gw@different.example", "t", time.Now()); err == nil {
		t.Fatal("a message without a header was accepted")
	}
}
