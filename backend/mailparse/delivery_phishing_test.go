package mailparse

import (
	"fmt"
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

// shopDispatchHTML is a shop's dispatch mail as the shipping-update services
// write it: the carrier in the subject, the tracking link behind the shop's own
// click tracker, pictures on a CDN, and the usual footer links.
const shopDispatchHTML = "From: Beispielshop <versand@beispielshop.de>\r\n" +
	"Date: Thu, 03 Sep 2026 09:12:00 +0200\r\n" +
	"Subject: Ihre DHL Sendung ist unterwegs\r\n" +
	"MIME-Version: 1.0\r\n" +
	"Content-Type: text/html; charset=UTF-8\r\n" +
	"\r\n" +
	`<html><body>` +
	`<img src="https://d1abcdef.cloudfront.net/logo.png" alt="Beispielshop">` +
	`<p>Ihre Bestellung 4711 ist unterwegs. Sendungsnummer: 00340434212345678901</p>` +
	`<a href="https://click.beispielshop.de/r/abc123?u=track">Sendung verfolgen</a>` +
	`<a href="https://www.beispielshop.de/konto">Mein Konto</a>` +
	`<a href="https://www.facebook.com/beispielshop">Facebook</a>` +
	`<div style="background:url(https://storage.googleapis.com/bucket/bg.png)"></div>` +
	`<p>Dein Beispielshop-Team</p>` +
	`</body></html>` + "\r\n"

// A shop may call the parcel "Ihre DHL Sendung" when its links stay home: its
// own site, its own click tracker. Pictures on cloud storage are not links.
func TestSubjectVoiceIsBelievedWhenTheLinksStayWithTheSender(t *testing.T) {
	parsed, err := Parse([]byte(shopDispatchHTML))
	if err != nil {
		t.Fatal(err)
	}
	notice := onlyNotice(t, parsed.Deliveries)
	if notice.Carrier != "dhl" || notice.TrackingNumber != "00340434212345678901" {
		t.Errorf("got %+v", notice)
	}
	// The backfill has to reach the same answer, or the next version bump
	// takes the parcel away again.
	scanned, _, err := DeliveryNoticesReaderScan(strings.NewReader(shopDispatchHTML))
	if err != nil {
		t.Fatal(err)
	}
	if len(scanned) != 1 || scanned[0] != notice {
		t.Errorf("the backfill read %+v, the fetch path %+v", scanned, notice)
	}
}

// The real fake, HTML part and all, without its signature line and without a
// spam verdict: the subject alone speaks as DPD, and the button leads to a
// storage bucket.
func TestSubjectVoiceIsRefusedWhenTheLinksLeave(t *testing.T) {
	raw := "From: Info <cs@seisendo.example.jp>\r\n" +
		"Date: Thu, 19 Nov 2026 15:11:54 +0000\r\n" +
		"Subject: Zustellinformation zu Ihrer DPD Sendung [Ref. 86274970]\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/html; charset=UTF-8\r\n" +
		"\r\n" +
		`<p>Sendungsnummer: 98168999926808372</p>` +
		`<p>Bitte vereinbaren Sie einen neuen Zustelltermin.</p>` +
		`<a href="https://idl30u6sv3fyh.s3.eu-west-1.amazonaws.com/fz4ryyy4.html">Neue Zustellung vereinbaren</a>` + "\r\n"
	parsed, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Deliveries) != 0 {
		t.Errorf("a notice linking a storage bucket produced parcels: %+v", parsed.Deliveries)
	}
}

func TestLinksVouchForSender(t *testing.T) {
	cases := []struct {
		name       string
		from       string
		hosts      []string
		incomplete bool
		want       bool
	}{
		{"own site and click tracker", "versand@beispielshop.de", []string{"click.beispielshop.de", "beispielshop.de", "facebook.com"}, false, true},
		{"multi-part public suffix", "orders@shop.co.uk", []string{"email.shop.co.uk"}, false, true},
		{"shipping notifier", "versand@beispielshop.de", []string{"beispielshop.parcellab.com"}, false, true},
		{"shopify's default sender", "store+123@t.shopifyemail.com", []string{"beispiel.myshopify.com", "shop.app"}, false, true},
		{"no links", "versand@beispielshop.de", nil, false, false},
		{"links read incompletely", "versand@beispielshop.de", []string{"beispielshop.de"}, true, false},
		{"only foreign links", "versand@beispielshop.de", []string{"example.org"}, false, false},
		{"storage bucket", "cs@seisendo.example.jp", []string{"idl30u6sv3fyh.s3.eu-west-1.amazonaws.com"}, false, false},
		{"home plus a short link", "versand@beispielshop.de", []string{"beispielshop.de", "bit.ly"}, false, false},
		{"home plus an IP address", "versand@beispielshop.de", []string{"beispielshop.de", "203.0.113.7"}, false, false},
		{"sender dressed up as a carrier", "info@dhl-paket-info.com", []string{"dhl-paket-info.com"}, false, false},
		{"link dressed up as a carrier", "versand@beispielshop.de", []string{"beispielshop.de", "dpdzustellung.de"}, false, false},
		{"carrier name split by hyphens", "versand@beispielshop.de", []string{"beispielshop.de", "fed-ex-tracking.com"}, false, false},
		{"two-word carrier name split by hyphens", "info@deutsche-post-info.com", []string{"deutsche-post-info.com"}, false, false},
		{"a stranger under the same public suffix", "a@one.github.io", []string{"two.github.io"}, false, false},
		{"the carrier's own site is no lookalike", "versand@beispielshop.de", []string{"beispielshop.de", "dhl.de"}, false, true},
		{"ups only as a whole word", "versand@startupshop.de", []string{"startupshop.de"}, false, true},
	}
	for _, tc := range cases {
		if got := linksVouchForSender(tc.from, tc.hosts, tc.incomplete); got != tc.want {
			t.Errorf("%s: linksVouchForSender = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMessageLinksKeepsLinkHostsNotResources(t *testing.T) {
	var links messageLinks
	links.add(`<img src="https://cdn.example.net/a.png"><img srcset='https://img.example.net/b.png 2x'>` +
		`<td background="https://bg.example.net/c.png"></td><div style="background: url(https://css.example.net/d.png)"></div>` +
		`<a href="https://WWW.Shop.example/x">x</a><a href='https://click.shop.example/y'>y</a>`)
	links.add("Plain text: https://www.shop.example/z and https://other.example/q")
	var content CategoryContent
	links.fill(&content)
	want := []string{"shop.example", "click.shop.example", "other.example"}
	if strings.Join(content.LinkHosts, ",") != strings.Join(want, ",") {
		t.Errorf("hosts = %v, want %v", content.LinkHosts, want)
	}
	if content.LinkHostsIncomplete {
		t.Error("a short message's links were all read")
	}

	var many messageLinks
	for i := 0; i < maxLinkHosts+1; i++ {
		many.add(fmt.Sprintf(`<a href="https://host%d.example/">`, i))
	}
	if !many.hostsIncomplete {
		t.Error("running out of host slots has to say the list is incomplete")
	}
}

// A link the scan cannot read is a link the sender check cannot refuse, so
// the spellings a browser follows anyway either count or make the list
// incomplete.
func TestMessageLinksDoesNotLoseLinksToSpelling(t *testing.T) {
	var upper messageLinks
	upper.add(`<a href="https://x.example/">home</a><a href="HTTPS://bucket.s3.amazonaws.com/p.html">go</a>`)
	if !containsString(upper.hosts, "bucket.s3.amazonaws.com") {
		t.Errorf("an upper-case scheme was not read: %v", upper.hosts)
	}
	for _, markup := range []string{
		`<a href="//bucket.s3.amazonaws.com/p.html">go</a>`,
		`<a href='https&#58;//bucket.s3.amazonaws.com/p.html'>go</a>`,
		`<a HREF = "https&colon;//bucket.s3.amazonaws.com/p.html">go</a>`,
	} {
		var links messageLinks
		links.add(`<a href="https://x.example/">home</a>` + markup)
		if !links.hostsIncomplete {
			t.Errorf("%s: a hidden href has to make the host list incomplete", markup)
		}
	}
	var plain messageLinks
	plain.add(`<a href="https://x.example/?a=1&amp;b=2">x</a><a href="#top">top</a><a href="mailto:a@x.example">m</a>`)
	if plain.hostsIncomplete {
		t.Error("ordinary hrefs were read as hidden ones")
	}

	var spaced messageLinks
	spaced.add(`<img src = "https://d1.cloudfront.net/logo.png"><a href="https://shop.example/">x</a>`)
	spaced.add("Besuchen Sie https://www.shop.example, um mehr zu sehen.")
	if strings.Join(spaced.hosts, ",") != "shop.example" {
		t.Errorf("hosts = %v, want only shop.example", spaced.hosts)
	}

	// The plain part must not spend the HTML part's candidate budget.
	var budget messageLinks
	budget.add(strings.Repeat("https://text.example/a ", maxDeliveryLinkCandidates-10))
	budget.add(strings.Repeat(`<a href="https://html.example/b">b</a>`, 20) +
		`<a href="https://nolp.dhl.de/nextt-online-public/set_identcodes.do?idc=00340434212345678901">t</a>`)
	if len(budget.delivery) != 1 {
		t.Errorf("the HTML part's tracking link was lost to the text part's URLs: %v", budget.delivery)
	}
}
