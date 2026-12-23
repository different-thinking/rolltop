// File overview: Tests for the second step of a sign-in and the account
// changes that ask for proof beyond a session.

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rolltop/backend/auth"
	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

const twoFactorTestPassword = "correct horse battery"

type twoFactorFixture struct {
	t       *testing.T
	db      *store.Store
	server  *Server
	handler http.Handler
	hash    string
}

func newTwoFactorFixture(t *testing.T) *twoFactorFixture {
	t.Helper()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	server, err := New(Options{Store: db, MasterKey: []byte("12345678901234567890123456789012"), SessionTTL: time.Hour, DisableBackgroundWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPasswordWithParams(twoFactorTestPassword, auth.Argon2idParams{Memory: 8, Iterations: 1, Parallelism: 1, SaltLength: 16, KeyLength: 32})
	if err != nil {
		t.Fatal(err)
	}
	return &twoFactorFixture{t: t, db: db, server: server, handler: server.Handler(), hash: hash}
}

func (f *twoFactorFixture) user(email string, admin bool) store.User {
	f.t.Helper()
	user, err := f.db.CreateUser(context.Background(), email, "Test", f.hash, admin)
	if err != nil {
		f.t.Fatal(err)
	}
	return user
}

// enableDirectly turns the second factor on in the store and returns the secret
// and one recovery code.
func (f *twoFactorFixture) enableDirectly(userID int64) (string, string) {
	f.t.Helper()
	ctx := context.Background()
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		f.t.Fatal(err)
	}
	encrypted, err := mmcrypto.EncryptString(f.server.masterKey, secret)
	if err != nil {
		f.t.Fatal(err)
	}
	codes, hashes, err := f.server.newRecoveryCodes()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.StartTwoFactorSetup(ctx, userID, encrypted); err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.EnableTwoFactor(ctx, userID, encrypted, 0, hashes, "", ""); err != nil {
		f.t.Fatal(err)
	}
	return secret, codes[0]
}

// currentCode reads the code off the same function that checks it, by trying.
func currentCode(t *testing.T, secret string) string {
	t.Helper()
	now := time.Now()
	for i := 0; i < 1_000_000; i++ {
		code := fmt.Sprintf("%06d", i)
		if step, ok := auth.MatchTOTP(secret, code, now); ok && step == now.Unix()/30 {
			return code
		}
	}
	t.Fatal("no code matches")
	return ""
}

// browser is a cookie jar in front of the handler.
type browser struct {
	f       *twoFactorFixture
	cookies map[string]string
}

func (f *twoFactorFixture) browser() *browser {
	return &browser{f: f, cookies: map[string]string{csrfCookie: "base"}}
}

func (b *browser) do(method, path string, body any) (int, map[string]any) {
	b.f.t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		b.f.t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	base := b.cookies[sessionCookie]
	if base == "" {
		base = b.cookies[csrfCookie]
	}
	req.Header.Set("X-CSRF-Token", b.f.server.csrfForBase(base))
	for name, value := range b.cookies {
		req.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	rec := httptest.NewRecorder()
	b.f.handler.ServeHTTP(rec, req)
	b.take(rec)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (b *browser) take(rec *httptest.ResponseRecorder) {
	for _, cookie := range rec.Result().Cookies() {
		if cookie.MaxAge < 0 || cookie.Value == "" {
			delete(b.cookies, cookie.Name)
			continue
		}
		b.cookies[cookie.Name] = cookie.Value
	}
	if b.cookies[csrfCookie] == "" {
		b.cookies[csrfCookie] = "base"
	}
}

func (b *browser) signedInAs() string {
	b.f.t.Helper()
	status, out := b.do("GET", "/api/bootstrap", nil)
	if status != http.StatusOK {
		b.f.t.Fatalf("bootstrap = %d", status)
	}
	user, _ := out["user"].(map[string]any)
	if user == nil {
		return ""
	}
	return user["email"].(string)
}

func (b *browser) login(email string) (int, map[string]any) {
	b.f.t.Helper()
	return b.do("POST", "/api/login", map[string]string{"email": email, "password": twoFactorTestPassword})
}

func TestLoginAsksForTheSecondFactor(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	secret, recovery := f.enableDirectly(user.ID)

	b := f.browser()
	status, out := b.login(user.Email)
	if status != http.StatusOK || out["second_factor"] != true {
		t.Fatalf("login = %d %v", status, out)
	}
	if b.cookies[sessionCookie] != "" || b.signedInAs() != "" {
		t.Fatal("the password alone opened a session")
	}
	if _, out := b.do("GET", "/api/bootstrap", nil); out["second_factor_pending"] != true {
		t.Fatalf("bootstrap does not report the pending sign-in: %v", out["second_factor_pending"])
	}
	if status, _ := b.do("POST", "/api/login/second-factor", map[string]string{"code": "nonsense"}); status != http.StatusBadRequest || b.signedInAs() != "" {
		t.Fatalf("a wrong code answered %d", status)
	}
	code := currentCode(t, secret)
	if status, out := b.do("POST", "/api/login/second-factor", map[string]string{"code": code}); status != http.StatusOK {
		t.Fatalf("the right code answered %d %v", status, out)
	}
	if got := b.signedInAs(); got != user.Email {
		t.Fatalf("signed in as %q", got)
	}
	if b.cookies[loginChallengeCookie] != "" {
		t.Fatal("the challenge outlived the sign-in")
	}

	// The same code again, from a second browser, is spent.
	other := f.browser()
	other.login(user.Email)
	if status, _ := other.do("POST", "/api/login/second-factor", map[string]string{"code": code}); status != http.StatusBadRequest {
		t.Fatalf("a used code answered %d", status)
	}
	// A recovery code works, once.
	if status, _ := other.do("POST", "/api/login/second-factor", map[string]string{"code": strings.ToUpper(recovery)}); status != http.StatusOK {
		t.Fatalf("a recovery code answered %d", status)
	}
	third := f.browser()
	third.login(user.Email)
	if status, _ := third.do("POST", "/api/login/second-factor", map[string]string{"code": recovery}); status != http.StatusBadRequest {
		t.Fatalf("a spent recovery code answered %d", status)
	}
}

// Every way into the app ends in loginUser, and none of them may hand out a
// session past the second factor.
func TestNoSignInPathGoesAroundTheSecondFactor(t *testing.T) {
	f := newTwoFactorFixture(t)
	ctx := context.Background()
	user := f.user("me@example.test", false)
	f.enableDirectly(user.ID)

	t.Run("plugin", func(t *testing.T) {
		b := f.browser()
		rec := httptest.NewRecorder()
		if err := f.server.LoginUserID(rec, httptest.NewRequest("GET", "/api/plugins/oidc/callback", nil), user.ID); err != nil {
			t.Fatal(err)
		}
		b.take(rec)
		if b.cookies[sessionCookie] != "" || b.cookies[loginChallengeCookie] == "" {
			t.Fatalf("cookies = %v", b.cookies)
		}
	})
	t.Run("password reset", func(t *testing.T) {
		b := f.browser()
		if err := f.db.CreatePasswordResetToken(ctx, user.ID, "", mmcrypto.TokenHash("token"), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		status, out := b.do("POST", "/api/password-reset/complete", map[string]string{"token": "token", "password": "another long password"})
		if status != http.StatusOK || out["second_factor"] != true {
			t.Fatalf("reset = %d %v", status, out)
		}
		if b.signedInAs() != "" {
			t.Fatal("a password reset opened a session")
		}
	})
	t.Run("someone else's session does not stay behind the challenge", func(t *testing.T) {
		first := f.user("first@example.test", false)
		b := f.browser()
		b.login(first.Email)
		if b.signedInAs() != first.Email {
			t.Fatal("plain sign-in failed")
		}
		if err := f.db.UpdateUserPasswordHash(ctx, user.ID, f.hash); err != nil {
			t.Fatal(err)
		}
		b.login(user.Email)
		if got := b.signedInAs(); got != "" {
			t.Fatalf("still signed in as %q", got)
		}
	})
}

func TestLoginChallengeCannotBeForgedOrOutliveThePassword(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	victim := f.user("victim@example.test", false)
	f.enableDirectly(user.ID)
	_, victimCode := f.enableDirectly(victim.ID)

	attempt := func(challenge string) int {
		b := f.browser()
		b.cookies[loginChallengeCookie] = challenge
		status, _ := b.do("POST", "/api/login/second-factor", map[string]string{"code": victimCode})
		return status
	}
	valid := f.server.signLoginChallenge(user, time.Now().Add(time.Minute))
	renamed := fmt.Sprintf("%d%s", victim.ID, valid[strings.Index(valid, "."):])
	expired := f.server.signLoginChallenge(victim, time.Now().Add(-time.Second))
	stale := f.server.signLoginChallenge(victim, time.Now().Add(time.Minute))
	if err := f.db.UpdateUserPasswordHash(context.Background(), victim.ID, "changed"); err != nil {
		t.Fatal(err)
	}
	for name, challenge := range map[string]string{"renamed": renamed, "expired": expired, "from an old password": stale, "nonsense": "1.2", "empty": ""} {
		if status := attempt(challenge); status != http.StatusUnauthorized {
			t.Errorf("%s challenge answered %d", name, status)
		}
	}
	// One user's code never opens another's sign-in.
	if status := attempt(valid); status != http.StatusBadRequest {
		t.Errorf("another user's recovery code answered %d", status)
	}
	if left, err := f.db.GetTwoFactor(context.Background(), victim.ID); err != nil || left.RecoveryCodesLeft != 10 {
		t.Errorf("another user's recovery code was spent: %+v %v", left, err)
	}
}

func TestSecondFactorAttemptsAreLimitedPerUser(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	f.enableDirectly(user.ID)
	limited := false
	for i := 0; i < 10 && !limited; i++ {
		// A new browser each time: the limit must not hang on the cookie.
		b := f.browser()
		b.login(user.Email)
		status, _ := b.do("POST", "/api/login/second-factor", map[string]string{"code": "000000x"})
		limited = status == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("codes can be tried without limit")
	}
}

func TestTwoFactorSetupAndRemoval(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	b, elsewhere := f.browser(), f.browser()
	b.login(user.Email)
	elsewhere.login(user.Email)

	if status, _ := b.do("POST", "/api/profile/security/two-factor/setup", map[string]string{"password": "wrong password"}); status != http.StatusBadRequest {
		t.Fatalf("setup with a wrong password answered %d", status)
	}
	status, out := b.do("POST", "/api/profile/security/two-factor/setup", map[string]string{"password": twoFactorTestPassword})
	if status != http.StatusOK {
		t.Fatalf("setup = %d %v", status, out)
	}
	secret := out["secret"].(string)
	if out["two_factor_enabled"] != false || !strings.Contains(out["otpauth_url"].(string), secret) {
		t.Fatalf("setup state = %v", out)
	}
	// A setup nobody confirmed locks nobody out.
	if _, out := f.browser().login(user.Email); out["second_factor"] != false {
		t.Fatal("an unconfirmed setup already guards the sign-in")
	}
	if stored, err := f.db.GetTwoFactor(context.Background(), user.ID); err != nil || strings.Contains(stored.SecretEncrypted, secret) {
		t.Fatalf("the secret is stored in clear: %v", err)
	}
	if status, _ := b.do("POST", "/api/profile/security/two-factor/enable", map[string]string{"code": "12"}); status != http.StatusBadRequest {
		t.Fatalf("a wrong code answered %d", status)
	}
	status, out = b.do("POST", "/api/profile/security/two-factor/enable", map[string]string{"code": currentCode(t, secret)})
	if status != http.StatusOK || out["two_factor_enabled"] != true || len(out["recovery_codes"].([]any)) != 10 {
		t.Fatalf("enable = %d %v", status, out)
	}
	recovery := out["recovery_codes"].([]any)
	if b.signedInAs() != user.Email || elsewhere.signedInAs() != "" {
		t.Fatal("turning it on must end the other sessions and keep this one")
	}
	if _, out := b.do("GET", "/api/profile/security", nil); out["secret"] != nil || out["recovery_codes"] != nil {
		t.Fatalf("the page hands the secrets out again: %v", out)
	}
	// It cannot be replaced by starting over, only turned off with proof.
	if status, _ := b.do("POST", "/api/profile/security/two-factor/setup", map[string]string{"password": twoFactorTestPassword}); status != http.StatusConflict {
		t.Fatalf("a second setup answered %d", status)
	}
	if status, _ := b.do("POST", "/api/profile/security/two-factor/disable", map[string]string{"password": twoFactorTestPassword, "code": "x"}); status != http.StatusBadRequest {
		t.Fatalf("disable without a code answered %d", status)
	}
	status, out = b.do("POST", "/api/profile/security/two-factor/recovery-codes", map[string]string{"password": twoFactorTestPassword, "code": recovery[0].(string)})
	if status != http.StatusOK || len(out["recovery_codes"].([]any)) != 10 {
		t.Fatalf("new recovery codes = %d %v", status, out)
	}
	if status, _ := b.do("POST", "/api/profile/security/two-factor/disable", map[string]string{"password": twoFactorTestPassword, "code": recovery[1].(string)}); status != http.StatusBadRequest {
		t.Fatal("a replaced recovery code still works")
	}
	if status, _ := b.do("POST", "/api/profile/security/two-factor/disable", map[string]string{"password": twoFactorTestPassword, "code": out["recovery_codes"].([]any)[0].(string)}); status != http.StatusOK {
		t.Fatalf("disable = %d", status)
	}
	if _, out := f.browser().login(user.Email); out["second_factor"] != false {
		t.Fatal("the second factor is still asked for")
	}
}

func TestAdminResetsAnotherUsersSecondFactorButNotTheirOwn(t *testing.T) {
	f := newTwoFactorFixture(t)
	admin := f.user("admin@example.test", true)
	user := f.user("user@example.test", false)
	f.enableDirectly(user.ID)
	reset := func(b *browser, id int64, password string) int {
		status, _ := b.do("POST", fmt.Sprintf("/api/admin/users/%d/two-factor/reset", id), map[string]string{"current_password": password})
		return status
	}
	a := f.browser()
	a.login(admin.Email)
	if status := reset(a, admin.ID, twoFactorTestPassword); status != http.StatusBadRequest {
		t.Fatalf("own reset answered %d", status)
	}
	if status := reset(a, user.ID, "wrong password"); status != http.StatusBadRequest {
		t.Fatalf("reset with a wrong password answered %d", status)
	}
	if status := reset(a, 9999, twoFactorTestPassword); status != http.StatusNotFound {
		t.Fatalf("reset of nobody answered %d", status)
	}
	if status := reset(a, user.ID, twoFactorTestPassword); status != http.StatusOK {
		t.Fatalf("reset answered %d", status)
	}
	b := f.browser()
	b.login(user.Email)
	if b.signedInAs() != user.Email {
		t.Fatal("the user still cannot sign in")
	}
	if status := reset(b, admin.ID, twoFactorTestPassword); status != http.StatusForbidden {
		t.Fatalf("a normal user's reset answered %d", status)
	}
}

func TestChangingTheBackupAddressTakesThePassword(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	ctx := context.Background()
	b := f.browser()
	b.login(user.Email)
	backup := func() string {
		got, err := f.db.GetUserByID(ctx, user.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.BackupEmail
	}
	if status, _ := b.do("POST", "/api/profile", map[string]string{"backup_email": "other@example.test", "current_password": "wrong password"}); status != http.StatusBadRequest || backup() != "" {
		t.Fatalf("wrong password = %d, address %q", status, backup())
	}
	if status, _ := b.do("POST", "/api/profile", map[string]string{"backup_email": "Other@example.test", "current_password": twoFactorTestPassword}); status != http.StatusOK || backup() != "other@example.test" {
		t.Fatalf("right password = %d, address %q", status, backup())
	}
	// Preferences that leave the address alone need no password.
	if status, _ := b.do("POST", "/api/profile", map[string]string{"backup_email": "other@example.test", "date_format": "dmy"}); status != http.StatusOK {
		t.Fatalf("display settings = %d", status)
	}
}

func TestLeavingThePasswordOutTakesAFreshSignIn(t *testing.T) {
	s := &Server{passwordConfirmGate: newBackoffGate(5, time.Second, time.Minute, time.Hour)}
	confirm := func(age time.Duration) bool {
		return s.confirmPassword(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), currentUser{SignedInAt: time.Now().Add(-age)}, "")
	}
	if !confirm(time.Minute) || confirm(freshSignIn+time.Second) {
		t.Fatal("a fresh sign-in must stand in for the password and an old one must not")
	}
}

func TestSigningOutElsewhereTouchesOnlyTheOwnSessions(t *testing.T) {
	f := newTwoFactorFixture(t)
	user, other := f.user("me@example.test", false), f.user("other@example.test", false)
	here, there, stranger := f.browser(), f.browser(), f.browser()
	here.login(user.Email)
	there.login(user.Email)
	stranger.login(other.Email)
	if _, out := here.do("GET", "/api/profile/security", nil); out["other_sessions"] != float64(1) {
		t.Fatalf("other sessions = %v", out["other_sessions"])
	}
	if status, _ := here.do("POST", "/api/profile/security/sessions/revoke-others", nil); status != http.StatusOK {
		t.Fatalf("revoke = %d", status)
	}
	if here.signedInAs() != user.Email || there.signedInAs() != "" || stranger.signedInAs() != other.Email {
		t.Fatal("the wrong sessions were ended")
	}
}

func TestPasswordResetSpendsItsTokenOnce(t *testing.T) {
	f := newTwoFactorFixture(t)
	ctx := context.Background()
	user := f.user("me@example.test", false)
	for _, token := range []string{"one", "two"} {
		if err := f.db.CreatePasswordResetToken(ctx, user.ID, "", mmcrypto.TokenHash(token), time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(token string) int {
		status, _ := f.browser().do("POST", "/api/password-reset/complete", map[string]string{"token": token, "password": "another long password"})
		return status
	}
	if status := complete("never issued"); status != http.StatusBadRequest {
		t.Fatalf("unknown token = %d", status)
	}
	if status := complete("one"); status != http.StatusOK {
		t.Fatalf("first use = %d", status)
	}
	for _, token := range []string{"one", "two"} {
		if status := complete(token); status != http.StatusBadRequest {
			t.Errorf("token %q after the reset = %d", token, status)
		}
	}
}

// A database that cannot be read is not a user without a second factor.
func TestLoginFailsClosedWhenTheSecondFactorCannotBeRead(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	f.enableDirectly(user.ID)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := f.server.LoginUserID(rec, httptest.NewRequest("GET", "/", nil), user.ID); err == nil {
		t.Fatal("the sign-in went through")
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("a cookie was set")
	}
}

func TestWaitingSignInEndsWithTheSecondFactor(t *testing.T) {
	f := newTwoFactorFixture(t)
	user, other := f.user("me@example.test", false), f.user("other@example.test", false)
	f.enableDirectly(user.ID)

	// Somebody else signing in on the same browser ends it.
	b := f.browser()
	b.login(user.Email)
	b.login(other.Email)
	if b.signedInAs() != other.Email || b.cookies[loginChallengeCookie] != "" {
		t.Fatalf("signed in as %q with challenge %q", b.signedInAs(), b.cookies[loginChallengeCookie])
	}

	// An administrator switching the second factor off ends it too: the code
	// the page asks for does not exist any more.
	b = f.browser()
	b.login(user.Email)
	if err := f.db.DisableTwoFactor(context.Background(), user.ID); err != nil {
		t.Fatal(err)
	}
	if _, out := b.do("GET", "/api/bootstrap", nil); out["second_factor_pending"] != false {
		t.Fatalf("still asking for a code: %v", out["second_factor_pending"])
	}
	b.cookies[loginChallengeCookie] = f.server.signLoginChallenge(user, time.Now().Add(time.Minute))
	if status, out := b.do("POST", "/api/login/second-factor", map[string]string{"code": "123456"}); status != http.StatusUnauthorized || out["code"] != "login_expired" {
		t.Fatalf("a code for nothing answered %d %v", status, out)
	}
	if b.login(user.Email); b.signedInAs() != user.Email {
		t.Fatal("the password alone does not sign in")
	}
}

func TestSigningOutADeviceStopsItsNotifications(t *testing.T) {
	f := newTwoFactorFixture(t)
	ctx := context.Background()
	user, other := f.user("me@example.test", false), f.user("other@example.test", false)
	const here, lost = "https://push.example.test/here", "https://push.example.test/lost"
	key := validPushSubscriptionBody(t)
	subscribe := func(userID int64, endpoint string) {
		t.Helper()
		var sub struct {
			Keys struct{ P256DH, Auth string }
		}
		if err := json.Unmarshal([]byte(key), &sub); err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.SaveWebPushSubscription(ctx, userID, store.WebPushSubscription{Endpoint: endpoint, P256DH: sub.Keys.P256DH, Auth: sub.Keys.Auth}); err != nil {
			t.Fatal(err)
		}
	}
	endpoints := func(userID int64) (out []string) {
		t.Helper()
		subs, err := f.db.ListWebPushSubscriptions(ctx, userID)
		if err != nil {
			t.Fatal(err)
		}
		for _, sub := range subs {
			out = append(out, sub.Endpoint)
		}
		return out
	}
	subscribe(user.ID, here)
	subscribe(user.ID, lost)
	subscribe(other.ID, "https://push.example.test/other")
	b := f.browser()
	b.login(user.Email)
	if status, _ := b.do("POST", "/api/profile/security/sessions/revoke-others", map[string]string{"push_endpoint": here}); status != http.StatusOK {
		t.Fatalf("revoke = %d", status)
	}
	if got := endpoints(user.ID); len(got) != 1 || got[0] != here {
		t.Fatalf("endpoints after signing out elsewhere = %v", got)
	}
	if err := f.db.UpdateUserPasswordHash(ctx, user.ID, f.hash); err != nil {
		t.Fatal(err)
	}
	if got := endpoints(user.ID); len(got) != 0 {
		t.Fatalf("endpoints after a new password = %v", got)
	}
	if got := endpoints(other.ID); len(got) != 1 {
		t.Fatalf("another user's endpoints = %v", got)
	}
}

func TestResetLinksEndWithWhatTheyWereSentFor(t *testing.T) {
	f := newTwoFactorFixture(t)
	ctx := context.Background()
	user, other := f.user("me@example.test", false), f.user("other@example.test", false)
	open := func(userID int64, sentTo, token string) {
		t.Helper()
		if err := f.db.CreatePasswordResetToken(ctx, userID, sentTo, token, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	valid := func(token string) bool {
		t.Helper()
		ok, err := f.db.PasswordResetTokenValid(ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	open(other.ID, "", "other")
	open(user.ID, "", "address")
	if _, err := f.db.UpdateUserBackupEmail(ctx, user.ID, "new@example.test"); err != nil {
		t.Fatal(err)
	}
	// A request that read the old address before the change comes too late.
	if err := f.db.CreatePasswordResetToken(ctx, user.ID, "", "late", time.Now().Add(time.Hour)); !store.IsNotFound(err) || valid("late") {
		t.Fatalf("a link to the replaced address = %v", err)
	}
	open(user.ID, "new@example.test", "password")
	if valid("address") || !valid("password") {
		t.Fatal("a new recovery address must end the links sent to the old one, and no later ones")
	}
	if err := f.db.UpdateUserPasswordHash(ctx, user.ID, f.hash); err != nil {
		t.Fatal(err)
	}
	if valid("password") || !valid("other") {
		t.Fatal("a new password must end the user's own open links and nobody else's")
	}
}

// A sign-in that found no second factor a moment ago must not open a session
// once there is one.
func TestSignInBesideSwitchingTheSecondFactorOn(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	issue := func() (*httptest.ResponseRecorder, error) {
		rec := httptest.NewRecorder()
		return rec, f.server.issueSession(rec, httptest.NewRequest("POST", "/api/login", nil), user.ID, false)
	}
	if _, err := issue(); err != nil {
		t.Fatal(err)
	}
	f.enableDirectly(user.ID)
	if n, err := f.db.CountOtherSessions(context.Background(), user.ID, ""); err != nil || n != 0 {
		t.Fatalf("%d sessions outlived it, %v", n, err)
	}
	rec, err := issue()
	if !errors.Is(err, store.ErrTwoFactorChanged) || len(rec.Result().Cookies()) != 0 {
		t.Fatalf("late sign-in = %v with cookies %v", err, rec.Result().Cookies())
	}
}

func TestNewRecoveryCodesAreHandedOutWhateverElseFails(t *testing.T) {
	f := newTwoFactorFixture(t)
	user := f.user("me@example.test", false)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	answer := func(once map[string]any) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.server.writeSecurityState(rec, httptest.NewRequest("POST", "/", nil), currentUser{User: user}, once)
		return rec
	}
	if rec := answer(map[string]any{"recovery_codes": []string{"aaaa-bbbb"}}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "aaaa-bbbb") {
		t.Fatalf("codes lost: %d %s", rec.Code, rec.Body)
	}
	if rec := answer(nil); rec.Code != http.StatusInternalServerError {
		t.Fatalf("without codes a failure answered %d", rec.Code)
	}
}
