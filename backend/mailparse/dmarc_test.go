package mailparse

import (
	"net/mail"
	"testing"
)

func TestDMARCFailed(t *testing.T) {
	for result, want := range map[string]bool{
		"mx.google.com; dmarc=fail (p=NONE) header.from=a.test": true,
		"mx.google.com; spf=pass; DMARC = fail":                 true,
		"dmarc=fail action=oreject":                             true,
		"mx.google.com; dmarc=pass":                             false,
		"mx.google.com; dkim=fail":                              false,
		"mx.google.com; dmarc=failsafe":                         false,
		"":                                                      false,
	} {
		if got := DMARCFailed(mail.Header{"Authentication-Results": {"other.test; spf=pass", result}}); got != want {
			t.Errorf("%q: failed = %t, want %t", result, got, want)
		}
	}
}
