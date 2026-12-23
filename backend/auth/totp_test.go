// File overview: Tests for one-time passwords and recovery codes.

package auth

import (
	"strings"
	"testing"
	"time"
)

// The SHA-1 vectors of RFC 6238, appendix B, cut to six digits.
func TestMatchTOTPAgreesWithTheRFC(t *testing.T) {
	secret := totpEncoding.EncodeToString([]byte("12345678901234567890"))
	for unix, code := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471",
		1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		step, ok := MatchTOTP(secret, code, time.Unix(unix, 0))
		if !ok || step != unix/30 {
			t.Errorf("code %s at %d: step %d ok %v", code, unix, step, ok)
		}
		if _, ok := MatchTOTP(secret, code, time.Unix(unix+90, 0)); ok {
			t.Errorf("code %s still counts 90 seconds later", code)
		}
	}
	if _, ok := MatchTOTP(secret, "287 082", time.Unix(59, 0)); !ok {
		t.Error("a code typed with a space was refused")
	}
	for _, bad := range []string{"", "28708", "2870822", "000000", "abcdef"} {
		if _, ok := MatchTOTP(secret, bad, time.Unix(59, 0)); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
	if _, ok := MatchTOTP("", "328482", time.Unix(59, 0)); ok {
		t.Error("an empty secret matched")
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, err := NewRecoveryCodes()
	if err != nil || len(codes) != recoveryCodeCount {
		t.Fatalf("codes = %v, err = %v", codes, err)
	}
	key := []byte("key")
	seen := map[string]bool{}
	for _, code := range codes {
		hash := RecoveryCodeHash(key, code)
		if seen[hash] {
			t.Fatal("a code came twice")
		}
		seen[hash] = true
		if RecoveryCodeHash(key, " "+strings.ToUpper(strings.ReplaceAll(code, "-", ""))+" ") != hash {
			t.Errorf("%s hashes differently without its dashes", code)
		}
	}
	if RecoveryCodeHash([]byte("other"), codes[0]) == RecoveryCodeHash(key, codes[0]) {
		t.Error("the hash does not depend on the key")
	}
}

func TestTOTPURL(t *testing.T) {
	want := "otpauth://totp/Rolltop:me+x@example.test?issuer=Rolltop&secret=ABC"
	if got := TOTPURL("Rolltop", "me+x@example.test", "ABC"); got != want {
		t.Fatalf("url = %s, want %s", got, want)
	}
}
