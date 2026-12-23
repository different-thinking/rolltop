package web

import (
	"context"
	"net/mail"
	"testing"

	"rolltop/backend/plugins"
	"rolltop/backend/store/storetest"
)

func TestSenderDomainVerified(t *testing.T) {
	pass := "mx.google.com; dkim=pass header.i=@brand.test; spf=pass smtp.mailfrom=brand.test; dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=brand.test"
	for name, test := range map[string]struct {
		host    string
		results []string
		want    bool
	}{
		"provider's own pass":       {"imap.gmail.com", []string{pass}, true},
		"pass split over headers":   {"imap.mail.me.com", []string{"dkim-verifier.icloud.com; dkim=pass", "dmarc.icloud.com; dmarc=pass header.from=mail.brand.test"}, true},
		"microsoft names no server": {"outlook.office365.com", []string{"spf=pass (sender IP is 192.0.2.1) smtp.mailfrom=brand.test; dmarc=pass action=none header.from=brand.test;compauth=pass reason=100"}, true},
		"yahoo writes no blank":     {"imap.mail.yahoo.com", []string{"atlas.mail.yahoo.com; dmarc=pass(p=REJECT,sp=REJECT) header.from=brand.test;"}, true},
		"fastmail":                  {"imap.fastmail.com", []string{"mx1.messagingengine.com; dmarc=pass policy.published-domain-policy=reject (p=reject) header.from=brand.test"}, true},
		"a comment is not a result": {"imap.gmail.com", []string{`mx.google.com; spf=pass (domain of "a;b"@x.test; dmarc=pass header.from=brand.test) smtp.mailfrom=x.test`}, false},
		"a quote is not a result":   {"imap.gmail.com", []string{`mx.google.com; spf=pass smtp.mailfrom="a; dmarc=pass header.from=brand.test; b"@x.test; dmarc=fail header.from=brand.test`}, false},
		"an open comment hides":     {"imap.gmail.com", []string{`mx.google.com; spf=pass (a \) b; dmarc=pass header.from=brand.test`}, false},
		"pass beside a fail":        {"imap.gmail.com", []string{"mx.google.com; dmarc=pass header.from=brand.test; dmarc=fail header.from=brand.test"}, false},
		"pass for another domain":   {"imap.gmail.com", []string{"mx.google.com; dmarc=pass header.from=evil.test"}, false},
		"pass that names no domain": {"imap.gmail.com", []string{"mx.google.com; dmarc=pass"}, false},
		"provider says fail":        {"imap.gmail.com", []string{"mx.google.com; dmarc=fail header.from=brand.test"}, false},
		"provider's fail, own pass": {"imap.gmail.com", []string{"mx.google.com; dmarc=fail header.from=brand.test", pass}, false},
		"provider silent, own pass": {"imap.fastmail.com", []string{"mx1.messagingengine.com; spf=pass", "evil.test; dmarc=pass header.from=brand.test"}, false},
		"another server's name":     {"imap.fastmail.com", []string{pass}, false},
		"lookalike of the name":     {"imap.gmail.com", []string{"notgoogle.com; dmarc=pass header.from=brand.test"}, false},
		"unnamed pass elsewhere":    {"imap.gmail.com", []string{"dmarc=pass header.from=brand.test; spf=pass"}, false},
		"host not known to stamp":   {"imap.example.com", []string{"mail.example.com; dmarc=pass header.from=brand.test"}, false},
		"no header":                 {"imap.gmail.com", nil, false},
		"no account":                {"", []string{pass}, false},
	} {
		header := mail.Header{"Authentication-Results": test.results}
		if got := senderDomainVerified(header, test.host, "Brand <news@mail.brand.test>"); got != test.want {
			t.Errorf("%s: verified = %t, want %t", name, got, test.want)
		}
	}
	if senderDomainVerified(mail.Header{"Authentication-Results": {pass}}, "imap.gmail.com", "") {
		t.Error("a message without a sender address was verified")
	}
}

func TestReportedAuthenticationIgnoresComments(t *testing.T) {
	reported := reportedAuthenticationFromHeader(mail.Header{"Authentication-Results": {
		`mx.example.test; spf=pass (a; dmarc=pass; b) smtp.mailfrom=x.test; dmarc=fail (p=NONE) header.from=brand.test`,
	}})
	if reported.DMARC == nil || reported.DMARC.Result != "fail" || reported.SPF == nil || reported.SPF.Result != "pass" {
		t.Fatalf("reported = %+v", reported)
	}
}

func TestBrandLogoNeedsAVerifiedSender(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	server := &Server{store: db}
	logo := map[string]senderVisualCacheEntry{"brand.test": {ok: true, visual: apiSenderVisual{PluginID: plugins.BIMIBrandIcons, URL: "/logo"}}}
	opts := senderVisualOptions{userDB: db.DB(), bimiEnabled: true, bimiCache: logo, cache: map[string]senderVisualCacheEntry{}}
	if _, ok := server.senderVisualWithOptions(ctx, 1, "news@brand.test", false, opts); ok {
		t.Fatal("an unverified sender got the brand's logo")
	}
	// The same thread may hold the real mail and the forged one.
	if visual, ok := server.senderVisualWithOptions(ctx, 1, "news@mail.brand.test", true, opts); !ok || visual.URL != "/logo" {
		t.Fatalf("a verified sender got %+v, %t", visual, ok)
	}
	if _, ok := server.senderVisualWithOptions(ctx, 1, "news@brand.test", false, opts); ok {
		t.Fatal("the verified answer was reused for the unverified sender")
	}
	if got := brandDomain("reader-4711.track.brand.co.uk."); got != "brand.co.uk" {
		t.Fatalf("lookup domain = %q, want the registered one", got)
	}
}
