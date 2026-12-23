// File overview: Tests for vCard import/export behavior.

package web

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"rolltop/backend/store"
)

func TestParseVCardsSupportsMultipleContacts(t *testing.T) {
	contacts, err := parseVCards([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Jane Sender\r\nN:Sender;Jane;;;\r\nEMAIL;TYPE=work:jane@example.test\r\nTEL;TYPE=cell,pref:+1 555 0101\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:3.0\r\nFN:Example Org\r\nORG:Example;Ops\r\nEMAIL:ops@example.test\r\nEND:VCARD\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(contacts) != 2 {
		t.Fatalf("contacts = %+v", contacts)
	}
	if contacts[0].DisplayName != "Jane Sender" || contacts[0].GivenName != "Jane" || contacts[0].FamilyName != "Sender" {
		t.Fatalf("first contact = %+v", contacts[0])
	}
	if len(contacts[0].Emails) != 1 || contacts[0].Emails[0].Email != "jane@example.test" {
		t.Fatalf("first emails = %+v", contacts[0].Emails)
	}
	if len(contacts[0].Phones) != 1 || !contacts[0].Phones[0].IsPrimary {
		t.Fatalf("first phones = %+v", contacts[0].Phones)
	}
	if contacts[1].Organization != "Example" || contacts[1].Department != "Ops" {
		t.Fatalf("second contact = %+v", contacts[1])
	}
}

func TestWriteVCardsEscapesAndIncludesMultipleContacts(t *testing.T) {
	contacts, err := parseVCards([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Comma\\, Name\r\nEMAIL:name@example.test\r\nEND:VCARD\r\nBEGIN:VCARD\r\nVERSION:3.0\r\nFN:Notes\r\nNOTE:line one\\nline two\r\nEMAIL:notes@example.test\r\nEND:VCARD\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	out := string(writeVCards(contacts))
	if strings.Count(out, "BEGIN:VCARD") != 2 {
		t.Fatalf("vcf = %s", out)
	}
	for _, want := range []string{"FN:Comma\\, Name", "EMAIL:name@example.test", "NOTE:line one\\nline two"} {
		if !strings.Contains(out, want) {
			t.Fatalf("vcf missing %q: %s", want, out)
		}
	}
}

// Only the character that marks a fold belongs to it; a space behind it is the
// writer's.
func TestVCardFoldsKeepTheirSpaces(t *testing.T) {
	note := strings.Repeat("word ", 60)
	card := []byte("BEGIN:VCARD\r\nFN:Fold\r\nNOTE:" + strings.TrimSpace(note) + "\r\nEND:VCARD\r\n")
	contacts, err := parseVCards(card)
	if err != nil {
		t.Fatal(err)
	}
	again, err := parseVCards(writeVCards(contacts))
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Notes != strings.TrimSpace(note) {
		t.Fatalf("notes after a round trip = %q", again[0].Notes)
	}
}

func TestVCardFoldedAfterEveryCharacterIsReadInTime(t *testing.T) {
	started := time.Now()
	lines := unfoldVCardLines("NOTE:" + strings.Repeat("\n x", 1_000_000))
	if len(lines) != 1 || len(lines[0]) != len("NOTE:")+1_000_000 {
		t.Fatalf("lines = %d", len(lines))
	}
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("unfolding took %s", took)
	}
}

func TestWriteVCardsKeepsALabelOnItsLine(t *testing.T) {
	out := string(writeVCards([]store.Contact{{
		DisplayName: "Label", Notes: "one\rtwo",
		Emails: []store.ContactEmail{{Label: "home\r\nEND:VCARD", Email: "a@example.test"}},
	}}))
	if strings.Count(out, "\nEND:VCARD") != 1 || strings.Contains(out, "one\rtwo") {
		t.Fatalf("vcf = %q", out)
	}
}

func TestWriteVCardsFoldsBetweenCharacters(t *testing.T) {
	note := strings.Repeat("Größenänderung ", 20) + "x"
	out := writeVCards([]store.Contact{{DisplayName: "Fold", Notes: note, Emails: []store.ContactEmail{{Email: "a@example.test"}}}})
	for _, line := range strings.Split(string(out), "\r\n") {
		if !utf8.ValidString(line) || len(line) > 75 {
			t.Fatalf("line = %q", line)
		}
	}
	if again, err := parseVCards(out); err != nil || len(again) != 1 || again[0].Notes != note {
		t.Fatalf("read back = %+v, err = %v", again, err)
	}
}
