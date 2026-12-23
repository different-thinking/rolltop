// File overview: Time-based one-time passwords (RFC 6238) and recovery codes.

package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 as every authenticator app implements it.
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriod      = 30
	totpDigits      = 6
	totpSecretBytes = 20
	// totpSkew is how many steps either side of now still count, for a phone
	// whose clock is a little off and a code typed as it runs out.
	totpSkew = 1

	recoveryCodeCount = 10
	recoveryCodeBytes = 10
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret returns a fresh secret in the spelling authenticator apps take.
func NewTOTPSecret() (string, error) {
	raw := make([]byte, totpSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return totpEncoding.EncodeToString(raw), nil
}

// TOTPURL is the otpauth address an authenticator app reads from the QR code.
func TOTPURL(issuer, account, secret string) string {
	query := url.Values{}
	query.Set("secret", secret)
	query.Set("issuer", issuer)
	// Written with %20: several apps show a plus sign as a plus sign.
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" + strings.ReplaceAll(query.Encode(), "+", "%20")
}

// MatchTOTP reports the time step a code belongs to. The caller has to record
// the step as used: within its minute and a half a code is otherwise good for
// anybody who watched it being typed.
func MatchTOTP(secret, code string, now time.Time) (int64, bool) {
	code = strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, code)
	key, err := totpEncoding.DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(key) == 0 || len(code) != totpDigits {
		return 0, false
	}
	current := now.Unix() / totpPeriod
	var matched int64
	found := false
	for step := current - totpSkew; step <= current+totpSkew; step++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(key, step)), []byte(code)) == 1 {
			matched, found = step, true
		}
	}
	return matched, found
}

func totpCode(key []byte, step int64) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, value%1_000_000)
}

// NewRecoveryCodes returns a set of single-use codes for a lost phone.
func NewRecoveryCodes() ([]string, error) {
	codes := make([]string, recoveryCodeCount)
	for i := range codes {
		raw := make([]byte, recoveryCodeBytes)
		if _, err := rand.Read(raw); err != nil {
			return nil, err
		}
		text := strings.ToLower(totpEncoding.EncodeToString(raw))
		codes[i] = text[:4] + "-" + text[4:8] + "-" + text[8:12] + "-" + text[12:]
	}
	return codes, nil
}

// RecoveryCodeHash is what is stored of a recovery code. It is keyed, so a copy
// of the database alone does not let anybody try codes against it, and it
// ignores the case and the dashes somebody typing from paper leaves out.
func RecoveryCodeHash(key []byte, code string) string {
	normalized := strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.ToLower(code))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("rolltop-recovery-code\x00"))
	mac.Write([]byte(normalized))
	return hex.EncodeToString(mac.Sum(nil))
}
