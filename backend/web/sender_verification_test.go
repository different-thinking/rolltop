package web

import (
	"context"
	"net/mail"
	"testing"

	"rolltop/backend/plugins"
	"rolltop/backend/store/storetest"
)

func TestSenderDomainVerified(t *testing.T) {
	pass := "mx.google.com; dkim=pass header.i=@brand.test; spf=pass smtp.mailfrom=brand.test; dmarc=pass (p=REJECT) header.from=brand.test"
	for name, test := range map[string]struct {
		host    string
		results []string
		want    bool
	}{
		"provider's own pass":                              {"imap.gmail.com", []string{pass}, true},
		"provider names its own site":                      {"imap.example.com", []string{"mail.example.com 1; dmarc=pass"}, true},
		"pass split over two headers":                      {"imap.example.com", []string{"mail.example.com; dkim=pass", "mail.example.com; dmarc=pass"}, true},
		"microsoft names no server":                        {"outlook.office365.com", []string{"spf=pass (sender IP is 192.0.2.1) smtp.mailfrom=brand.test; dmarc=pass action=none"}, true},
		"provider says fail":                               {"imap.gmail.com", []string{"mx.google.com; dmarc=fail"}, false},
		"provider says fail, forged pass":                  {"imap.gmail.com", []string{"mx.google.com; dmarc=fail", pass}, false},
		"provider silent on dmarc, forged pass by another": {"imap.example.com", []string{"mail.example.com; spf=pass", "evil.test; dmarc=pass"}, false},
		"another server's name":                            {"imap.example.com", []string{pass}, false},
		"lookalike of the server's name":                   {"imap.example.com", []string{"notexample.com; dmarc=pass"}, false},
		"unnamed pass elsewhere":                           {"imap.example.com", []string{"dmarc=pass; spf=pass"}, false},
		"no header":                                        {"imap.gmail.com", nil, false},
		"no account":                                       {"", []string{pass}, false},
	} {
		header := mail.Header{"Authentication-Results": test.results}
		if got := senderDomainVerified(header, test.host); got != test.want {
			t.Errorf("%s: verified = %t, want %t", name, got, test.want)
		}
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
