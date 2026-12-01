// File overview: Whether a message's links vouch for its sender -- the test that
// lets a shop write "Ihre DHL Sendung" in a subject line while a fake delivery
// notice cannot.
//
// A shop's dispatch mail and a phishing mail can say the same words. Where they
// send the reader differs: the shop links its own site (through its own click
// tracker, or a shipping-notification service it hired), the fake links a page
// the sender put somewhere else -- a storage bucket, a free site builder, a
// short link, a domain named after the carrier. So a message that calls the
// parcel "Ihre DHL Sendung" without being DHL is believed only when its links
// stay with its sender and none of them leaves for a place like that.
package mailparse

import (
	"net"
	"strings"

	"golang.org/x/net/publicsuffix"
)

// shippingNotifierHosts are the services shops hire to send their dispatch and
// tracking mail. Their links stand in for the shop's own: the parcel page the
// reader is sent to lives on the service, not on the shop. A host matches when
// it is one of these or a subdomain of one. Keep this list to services whose
// whole business is order and shipping notification -- a generic newsletter
// click tracker is as available to a phishing sender as to a shop.
var shippingNotifierHosts = []string{
	"parcellab.com", "parcellab.app",
	"aftership.com",
	"shopify.com", "myshopify.com", "shopifyemail.com", "shop.app",
	"sendcloud.com", "sendcloud.sc", "shipping-portal.com",
	"narvar.com",
	"shipstation.com",
	"parcelperform.com",
	"sevensenders.com",
}

// anonymousLinkHosts are places anybody can put a page in a minute without
// owning a domain: cloud storage buckets and CDNs, free site builders and app
// hosting, tunnels, and link shorteners. A shop's dispatch mail does not send
// the reader to one -- its images may live there, which is why only links and
// never resources are read -- and the fake delivery notice almost always does.
// A host matches when it is one of these or a subdomain of one.
var anonymousLinkHosts = []string{
	// Storage and CDNs.
	"amazonaws.com", "cloudfront.net", "blob.core.windows.net", "web.core.windows.net",
	"azurewebsites.net", "azureedge.net", "storage.googleapis.com", "googleusercontent.com",
	"firebaseapp.com", "firebasestorage.app", "web.app", "appspot.com", "r2.dev",
	"digitaloceanspaces.com", "backblazeb2.com", "ipfs.io", "dweb.link",
	// Free sites and app hosting.
	"github.io", "gitlab.io", "pages.dev", "workers.dev", "netlify.app", "vercel.app",
	"herokuapp.com", "onrender.com", "glitch.me", "repl.co", "weebly.com", "wixsite.com",
	"webflow.io", "000webhostapp.com", "sites.google.com", "forms.gle", "jimdosite.com",
	"godaddysites.com", "square.site", "framer.website", "notion.site",
	// Tunnels.
	"ngrok.io", "ngrok-free.app", "ngrok.app", "trycloudflare.com", "loca.lt",
	// Link shorteners.
	"bit.ly", "tinyurl.com", "is.gd", "cutt.ly", "rb.gy", "t.ly", "shorturl.at",
	"ow.ly", "buff.ly", "rebrand.ly", "tiny.cc", "s.id", "goo.gl", "t.co", "v.gd",
}

// linksVouchForSender reports whether a message's links back up the address it
// came from: at least one leads to the sender's own site or to a
// shipping-notification service, and none leads anywhere anonymous or to a
// site posing as a carrier. A message whose links could not all be read cannot
// prove the second half, and a message without links proves neither.
func linksVouchForSender(from string, hosts []string, incomplete bool) bool {
	if incomplete || len(hosts) == 0 {
		return false
	}
	senderHost := senderDomain(from)
	home := registeredSite(senderHost)
	if home == "" || suspectLinkHost(senderHost) {
		return false
	}
	vouched := false
	for _, host := range hosts {
		if suspectLinkHost(host) {
			return false
		}
		if registeredSite(host) == home || hostIn(host, shippingNotifierHosts) {
			vouched = true
		}
	}
	return vouched
}

// suspectLinkHost reports a host no shop sends its customers to: a bare IP
// address, an anonymous host, or a domain dressed up as a carrier's.
func suspectLinkHost(host string) bool {
	if host == "" || strings.HasPrefix(host, "[") || net.ParseIP(host) != nil {
		return true
	}
	return hostIn(host, anonymousLinkHosts) || carrierLookalike(host)
}

// carrierLookalike reports a domain that carries a carrier's name without being
// one of that carrier's own: "dhl-paket-info.com", "dpdzustellung.de". Only the
// registrable label is read -- "dhl" in "groups.dhl.example" is a subdomain the
// domain's owner chose, not a name it registered -- and "ups" is matched only as
// a whole word, because it starts too many ordinary ones.
func carrierLookalike(host string) bool {
	if hostOfCarrier(host) {
		return false
	}
	site := registeredSite(host)
	if site == "" {
		return false
	}
	suffix, _ := publicsuffix.PublicSuffix(site)
	label := strings.TrimSuffix(strings.TrimSuffix(site, suffix), ".")
	tokens := strings.FieldsFunc(label, func(r rune) bool {
		return !(r >= 'a' && r <= 'z')
	})
	// A name may be split across the separators a domain is written with --
	// "fed-ex-tracking", "deutsche-post-info" -- so it is looked for at the start
	// of each token with the tokens after it run together, not inside one token.
	runs := make([]string, len(tokens))
	for i := range tokens {
		runs[i] = strings.Join(tokens[i:], "")
	}
	for _, carrier := range deliveryCarriers {
		for _, name := range carrierNames[carrier.Key] {
			name = strings.ReplaceAll(name, " ", "")
			for i, token := range tokens {
				if token == name || (name != "ups" && strings.HasPrefix(runs[i], name)) {
					return true
				}
			}
		}
	}
	return false
}

// hostOfCarrier reports a host that belongs to a carrier: one of its tracking
// hosts or the domains its mail comes from.
func hostOfCarrier(host string) bool {
	for _, carrier := range deliveryCarriers {
		if hostIn(host, carrier.linkHosts) || hostIn(host, carrier.senderDomains) {
			return true
		}
	}
	return false
}

// senderDomain is the lower-cased domain of a From address.
func senderDomain(from string) string {
	address := strings.ToLower(BareAddress(from))
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return ""
	}
	return strings.TrimSuffix(address[at+1:], ".")
}

// registeredSite is the part of a host somebody registered -- "shop.co.uk"
// for "click.shop.co.uk" -- read from the public suffix list, so a shop's click
// tracker on its own subdomain is its own site and two strangers under one
// public suffix are not. Empty for a host that is itself a public suffix or not
// a name at all.
//
// It is not invoice_due.go's registrableDomain, on purpose: that one keys stored
// invoice issuers and uses a short suffix list so its answers never move; this
// one only ever decides in the moment, and a stranger's site counted as the
// sender's own would be the hole this file exists to close.
func registeredSite(host string) string {
	if host == "" {
		return ""
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return ""
	}
	return site
}

func hostIn(host string, domains []string) bool {
	for _, domain := range domains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}
