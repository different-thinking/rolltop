package mailparse

import (
	"net/mail"
	"strings"
	"testing"
)

// fakeDPDNoticeLines is a real fake: a "DPD" delivery notice sent from a
// hijacked Japanese web host, with a "Sendungsnummer" and a button to a page on
// a rented storage bucket. The receiving server marked it as spam. The digit
// padding after "Team" is the sender's, there to throw off filters.
var fakeDPDNoticeLines = []string{
	"Return-Path: <cs@seisendo.example.jp>",
	"Date: Thu, 19 Nov 2026 15:11:54 +0000",
	"Subject: Zustellinformation zu Ihrer DPD Sendung [Ref. 86274970]",
	"From: Info <cs@seisendo.example.jp>",
	"Message-ID: <50DAA043-5730-BC5A-5E26-0E63F4025F6B@seisendo.example.jp>",
	"To: reader@example.com",
	"MIME-Version: 1.0",
	"Content-Type: text/plain; charset=UTF-8",
	"%SPAM%",
	"",
	"DPDZustellinformation",
	"",
	"Sendungsnummer",
	"981689999268DPD08372",
	"",
	"Guten Tag,",
	"bei der Zustellung wurde niemand unter der angegebenen Adresse angetroffen.",
	"Bitte vereinbaren Sie einen neuen Zustelltermin.848074",
	"https://idl30u6sv3fyh.s3.eu-west-1.amazonaws.com/fz4ryyy4.html4298073",
	"Mit freundlichen Gruessen",
	"Ihr DPD Team83688926",
	"DPD Deutschland GmbH, Wailandtstrasse 1, 63741 Aschaffenburg",
	"",
}

func fakeDPDNotice(spamHeader string) string {
	return strings.ReplaceAll(strings.Join(fakeDPDNoticeLines, "\r\n"), "%SPAM%", spamHeader)
}

// The notice the receiving server called spam names no parcel, on the fetch
// path and on the backfill alike.
func TestSpamMarkedDeliveryNoticeNamesNoParcel(t *testing.T) {
	raw := fakeDPDNotice("X-Spam: Yes")
	parsed, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if !parsed.MarkedSpam {
		t.Error("X-Spam: Yes was not read as a spam verdict")
	}
	if len(parsed.Deliveries) != 0 {
		t.Errorf("a spam-marked notice produced parcels: %+v", parsed.Deliveries)
	}
	scanned, _, err := DeliveryNoticesReaderScan(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned) != 0 {
		t.Errorf("the backfill read parcels out of a spam-marked notice: %+v", scanned)
	}
}

// The same notice with no verdict -- a server that files spam into a folder
// instead of labelling it, or one that missed it -- is still refused: it speaks
// as DPD and DPD did not send it.
func TestCarrierImpersonationNamesNoParcel(t *testing.T) {
	raw := fakeDPDNotice("X-Spam: No")
	parsed, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.MarkedSpam {
		t.Error("X-Spam: No was read as a spam verdict")
	}
	if len(parsed.Deliveries) != 0 {
		t.Errorf("a notice impersonating DPD produced parcels: %+v", parsed.Deliveries)
	}
}

func TestCarrierImpersonationVoices(t *testing.T) {
	sent := sentAt(t)
	refused := []struct {
		name    string
		content CategoryContent
	}{
		{"subject speaks as the carrier", CategoryContent{
			Subject: "Ihr DHL-Paket konnte nicht zugestellt werden",
			Text:    "Sendungsnummer: 00340434212345678901. Jetzt neuen Termin waehlen.",
		}},
		{"signed as the carrier's team", CategoryContent{
			Subject: "Zustellung fehlgeschlagen",
			Text:    "Sendungsnummer: 12345678901234. Bitte bestaetigen Sie Ihre Adresse. Ihr Hermes-Team",
		}},
		{"another carrier's real link exempts nothing", CategoryContent{
			Subject: "Zustellung fehlgeschlagen",
			Text:    "Sendungsnummer: 01234567890123. Neuen Termin vereinbaren. Ihr DPD Team",
			DeliveryLinks: []string{
				"https://nolp.dhl.de/nextt-online-public/set_identcodes.do?idc=00340434212345678901",
			},
		}},
		{"english signature", CategoryContent{
			Subject: "Delivery attempt failed",
			Text:    "Tracking number: 1Z999AA10123456784. Pay the redelivery fee here. Your UPS Team",
		}},
	}
	for _, tc := range refused {
		if got := ExtractDeliveryNotices(tc.content, "service@paket-hilfe.example", sent); len(got) != 0 {
			t.Errorf("%s: got %+v, want nothing", tc.name, got)
		}
	}

	// The carrier's own mail speaks in its own voice, and that is fine.
	own := CategoryContent{
		Subject: "Ihre DPD Sendung kommt heute",
		Text:    "Paketnummer: 01234567890123. Ihr DPD Team",
	}
	if got := ExtractDeliveryNotices(own, "DPD <noreply@service.dpd.de>", sent); len(got) != 1 {
		t.Errorf("the carrier's own notice: got %+v, want one parcel", got)
	}

	// A shop relaying the carrier's notice with the carrier's tracking link is
	// let through: that link is what a phishing page has no use for.
	relayed := CategoryContent{
		Subject: "Ihre DHL Sendung ist unterwegs",
		Text:    "Ihre Bestellung ist auf dem Weg.",
		DeliveryLinks: []string{
			"https://nolp.dhl.de/nextt-online-public/set_identcodes.do?idc=00340434212345678901",
		},
	}
	if got := ExtractDeliveryNotices(relayed, "versand@beispielshop.de", sent); len(got) != 1 {
		t.Errorf("a shop relaying the carrier's link: got %+v, want one parcel", got)
	}

	// A shop describing the carrier is not signing as it.
	described := CategoryContent{
		Subject: "Your order has shipped",
		Text:    "Tracking number: 1Z999AA10123456784. The UPS team will contact you to arrange delivery.",
	}
	if got := ExtractDeliveryNotices(described, "orders@shop.example", sent); len(got) != 1 {
		t.Errorf("a shop describing the carrier: got %+v, want one parcel", got)
	}

	// A shop that names the carrier in its own voice is untouched.
	shop := CategoryContent{
		Subject: "Deine Bestellung wurde versendet",
		Text:    "Wir haben dein Paket mit DPD versendet. Sendungsnummer: 01234567890123. Dein Beispielshop-Team",
	}
	if got := ExtractDeliveryNotices(shop, "versand@beispielshop.de", sent); len(got) != 1 {
		t.Errorf("a shop's own dispatch mail: got %+v, want one parcel", got)
	}
}

func TestSpamVerdict(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"X-Spam: Yes", true},
		{"X-Spam: yes", true},
		{"X-Spam-Flag: YES", true},
		{"X-Spam-Status: Yes, score=9.1 required=5.0 tests=URIBL_BLOCKED", true},
		{"X-Spam-Status: No, score=-1.0 required=5.0", false},
		{"X-Spam: No", false},
		{"X-Spam-Flag: NO", false},
		{"X-Spamd-Bar: +++++++++", false},
		{"X-Other: Yes", false},
	}
	for _, tc := range cases {
		msg, err := mail.ReadMessage(strings.NewReader(tc.header + "\r\nSubject: x\r\n\r\nbody\r\n"))
		if err != nil {
			t.Fatal(err)
		}
		if got := SpamVerdict(msg.Header); got != tc.want {
			t.Errorf("%q: SpamVerdict = %v, want %v", tc.header, got, tc.want)
		}
	}
	if SpamVerdict(nil) {
		t.Error("a nil header is no verdict")
	}
}
