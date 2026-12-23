package mailparse

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func helperScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTextHelperDoesNotSeeTheServersEnvironment(t *testing.T) {
	t.Setenv("ROLLTOP_MASTER_KEY", "not-for-helpers")
	t.Setenv("DATABASE_URL", "also-not-for-helpers")
	out, err := runTextHelper(context.Background(), 1<<16, helperScript(t, "env"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "not-for-helpers") {
		t.Fatalf("helper environment carries server settings:\n%s", out)
	}
	if !strings.Contains(string(out), "PATH=") {
		t.Fatalf("helper environment has no PATH:\n%s", out)
	}
}

func TestTextHelperOutputIsBoundedWhileItIsRead(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	out, err := runTextHelper(context.Background(), 1<<20, helperScript(t, "while :; do echo 0123456789012345678901234567890123456789; done"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if len(out) != 1<<20 {
		t.Fatalf("output = %d bytes, want the limit", len(out))
	}
	if took := time.Since(started); took > 30*time.Second {
		t.Fatalf("an endless helper was read for %s", took)
	}
	if grown := after.TotalAlloc - before.TotalAlloc; grown > 32<<20 {
		t.Fatalf("reading a bounded output allocated %d bytes", grown)
	}
}

func TestTextHelperStopsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := runTextHelper(ctx, 1<<10, helperScript(t, "sleep 8; :")); err == nil {
		t.Fatal("a helper past its deadline reported success")
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("helper outlived its deadline by %s", took)
	}
}

func TestTextHelperMemoryIsBounded(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("address space limits are a Linux matter here")
	}
	out, err := runTextHelper(context.Background(), 1<<10, helperScript(t, `ulimit -v; echo "$1"`), "a b $HOME")
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "262144\na b $HOME\n" {
		t.Fatalf("helper saw %q, want the limit and its argument untouched", out)
	}
	if _, err := runTextHelper(context.Background(), 1<<10, "no-such-helper"); err == nil {
		t.Fatal("a missing helper reported success")
	}
}

// officeZip builds a document whose first part holds text and whose other parts
// unpack to far more than they weigh.
func officeZip(t *testing.T, padding int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	write := func(name string, parts ...io.Reader) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(w, io.MultiReader(parts...)); err != nil {
			t.Fatal(err)
		}
	}
	write("word/document.xml", strings.NewReader("<w:document><w:t>needle</w:t></w:document>"))
	for i := range padding {
		write("word/header"+string(rune('a'+i))+".xml",
			strings.NewReader("<w:hdr>"), strings.NewReader(strings.Repeat("<w:p></w:p>", 1<<20)), strings.NewReader("</w:hdr>"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestOfficeDocumentIsBoundedAcrossItsParts(t *testing.T) {
	left := int64(maxOfficeInflatedBytes)
	reader := boundedReader{r: strings.NewReader(strings.Repeat("x", 64)), left: &left, deadline: time.Now().Add(time.Minute)}
	if n, err := io.Copy(io.Discard, reader); err != nil || n != 64 || left != maxOfficeInflatedBytes-64 {
		t.Fatalf("shared allowance: n=%d err=%v left=%d", n, err, left)
	}

	data := officeZip(t, 12) // about 130 MB unpacked
	text, err := extractDOCXText(data)
	if err != errExtractionBudget {
		t.Fatalf("reading stopped at the limit reports %v", err)
	}
	if text != "needle" {
		t.Fatalf("text = %q, want what was read before the limit", text)
	}
	left = 0
	if _, err := io.Copy(io.Discard, reader); err != errExtractionBudget {
		t.Fatalf("a spent allowance answered %v", err)
	}
}

func TestAttachmentsOfOneMessageShareTheirReadingTime(t *testing.T) {
	original := pdfTextExtractor
	defer func() { pdfTextExtractor = original }()
	calls := 0
	pdfTextExtractor = func([]byte) (string, error) { calls++; return "text", nil }

	raw := "From: a@example.test\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: application/pdf; name=one.pdf\r\n\r\n%PDF\r\n" +
		"--b\r\nContent-Type: application/pdf; name=two.pdf\r\n\r\n%PDF\r\n--b--\r\n"
	parsed, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Files) != 2 {
		t.Fatalf("files = %d", len(parsed.Files))
	}
	if parsed.Files[0].extracted.budget != parsed.Files[1].extracted.budget {
		t.Fatal("attachments of one message do not share a budget")
	}
	parsed.extraction.left = 0
	calls = 0
	files := []Attachment{{Filename: "x.pdf", Data: []byte("%PDF"), extracted: &extractedText{budget: parsed.extraction}}}
	if got := files[0].SearchableText(); got != "" || calls != 0 {
		t.Fatalf("a spent budget still read an attachment: %q, %d calls", got, calls)
	}
}

func TestTicketAndInvoicePDFsAreChargedToTheMessage(t *testing.T) {
	original := pdfTextExtractor
	defer func() { pdfTextExtractor = original }()
	calls := 0
	pdfTextExtractor = func([]byte) (string, error) { calls++; return "Rechnung", nil }

	raw := "From: a@example.test\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: application/pdf; name=ticket.pdf\r\n\r\n%PDF\r\n--b--\r\n"
	parsed, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	read := func() int {
		calls = 0
		ExtractTravelBookings(TravelInput{From: "a@example.test", Files: parsed.TravelFiles()})
		return calls
	}
	if got := read(); got != 1 {
		t.Fatalf("ticket reader opened %d files, want 1", got)
	}
	parsed.extraction.left = 0
	if got := read(); got != 0 {
		t.Fatalf("a spent budget still read %d tickets", got)
	}

	calls = 0
	scan := &categoryScan{collectDocuments: true, extraction: &extractionBudget{}}
	scan.addDocument("rechnung.pdf", "application/pdf", nil, strings.NewReader("%PDF"))
	if calls != 0 || !scan.droppedFile {
		t.Fatalf("calls = %d, dropped = %t: an unread document must leave the scan incomplete", calls, scan.droppedFile)
	}
}

// A document read in part may hold the line that settles the bill in the other
// part, so it must not raise a reminder on either path.
func TestInvoiceReadInPartIsNotRecordedAsOpen(t *testing.T) {
	raw := func(document []byte) string {
		return "From: noreply@example.test\r\nAuto-Submitted: auto-generated\r\nSubject: Rechnung 4711\r\nDate: Mon, 02 Mar 2026 10:00:00 +0100\r\n" +
			"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n\r\nRechnungsnummer: RE-4711\r\nGesamtbetrag: 119,00 EUR\r\nZahlbar bis 16.03.2026\r\n" +
			"--b\r\nContent-Type: application/octet-stream; name=rechnung.docx\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
			base64.StdEncoding.EncodeToString(document) + "\r\n--b--\r\n"
	}
	for name, test := range map[string]struct {
		parts int
		whole bool
	}{"read to the end": {1, true}, "stopped at the limit": {12, false}} {
		message := raw(officeZip(t, test.parts))
		_, complete, err := InvoiceNoticeReaderScan(strings.NewReader(message))
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := Parse([]byte(message))
		if err != nil {
			t.Fatal(err)
		}
		if complete != test.whole || (parsed.Invoice != nil) != test.whole {
			t.Errorf("%s: scan complete = %t, invoice at fetch = %v", name, complete, parsed.Invoice)
		}
	}
}

// A .doc needs a parser for a format nobody maintains one for, and it would run
// on mail nobody has opened. The file stays an attachment; its text is not read.
func TestLegacyWordDocumentIsNotHandedToAProgram(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "called")
	for _, name := range []string{"antiword", "catdoc"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n: > '"+marker+"'\necho text\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	text := Attachment{Filename: "legacy.doc", ContentType: "application/msword", Data: []byte("doc")}.SearchableText()
	if text != "" {
		t.Fatalf("searchable text = %q", text)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("an external program read the document")
	}
}
