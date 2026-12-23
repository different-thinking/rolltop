// File overview: The second step of a sign-in, and the settings around it.

package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"rolltop/backend/auth"
	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/plugins"
	"rolltop/backend/store"
)

const (
	// loginChallengeCookie says that this browser has passed the first step of a
	// sign-in and still owes the second. It is not a session: nothing but the
	// second step reads it.
	loginChallengeCookie = "rolltop_login_challenge"
	loginChallengeTTL    = 10 * time.Minute
	// freshSignIn is how long a sign-in stands in for the password it took.
	freshSignIn = 10 * time.Minute

	twoFactorIssuer       = "Rolltop"
	wrongSecondFactorText = "That code is not valid. Codes work once and for about a minute."
)

// loginUser signs a user in, or asks for their second factor first and reports
// that it did. It is the one place a session comes from, which is what makes
// the second factor hold for every way in: the password, a password reset and a
// plugin such as OIDC all end here. Do not call issueSession from anywhere but
// here and from the second step.
func (s *Server) loginUser(w http.ResponseWriter, r *http.Request, userID int64) (secondFactor bool, err error) {
	twoFactor, err := s.store.GetTwoFactor(r.Context(), userID)
	if err != nil {
		return false, err
	}
	if !twoFactor.Enabled() {
		// Switched on since that answer, it is asked for after all.
		if err := s.issueSession(w, r, userID, false); !errors.Is(err, store.ErrTwoFactorChanged) {
			return false, err
		}
	}
	user, err := s.store.GetUserByID(r.Context(), userID)
	if err != nil {
		return false, err
	}
	// Whoever was signed in here is not the person signing in now.
	if cookie, err := r.Cookie(sessionCookie); err == nil && cookie.Value != "" {
		if err := s.store.DeleteSession(r.Context(), mmcrypto.TokenHash(cookie.Value)); err != nil {
			return false, err
		}
		s.clearCookie(w, r, sessionCookie)
	}
	expires := time.Now().Add(loginChallengeTTL)
	http.SetCookie(w, &http.Cookie{
		Name:     loginChallengeCookie,
		Value:    s.signLoginChallenge(user, expires),
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cookieSecureFor(r),
	})
	return true, nil
}

func (s *Server) clearCookie(w http.ResponseWriter, r *http.Request, name string) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.cookieSecureFor(r)})
}

// signLoginChallenge writes who still owes a second factor and until when. The
// signature covers the password hash too, so a challenge somebody obtained with
// a password dies with that password.
func (s *Server) signLoginChallenge(user store.User, expires time.Time) string {
	claim := strconv.FormatInt(user.ID, 10) + "." + strconv.FormatInt(expires.Unix(), 10)
	mac := hmac.New(sha256.New, s.masterKey)
	mac.Write([]byte("rolltop-login-challenge\x00" + claim + "\x00" + user.PasswordHash))
	return claim + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// pendingLogin returns the user this browser's challenge was made out to. A
// missing, expired or altered one is store.ErrNotFound, and so is one whose user
// has no second factor any more: an administrator switched it off for them, and
// the password alone signs them in again.
func (s *Server) pendingLogin(r *http.Request) (store.User, error) {
	cookie, err := r.Cookie(loginChallengeCookie)
	if err != nil {
		return store.User{}, store.ErrNotFound
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 3 {
		return store.User{}, store.ErrNotFound
	}
	userID, idErr := strconv.ParseInt(parts[0], 10, 64)
	expires, expiresErr := strconv.ParseInt(parts[1], 10, 64)
	if idErr != nil || expiresErr != nil || time.Now().Unix() >= expires {
		return store.User{}, store.ErrNotFound
	}
	user, err := s.store.GetUserByID(r.Context(), userID)
	if err != nil {
		return store.User{}, err
	}
	if !hmac.Equal([]byte(cookie.Value), []byte(s.signLoginChallenge(user, time.Unix(expires, 0)))) {
		return store.User{}, store.ErrNotFound
	}
	twoFactor, err := s.store.GetTwoFactor(r.Context(), user.ID)
	if err != nil {
		return store.User{}, err
	}
	if !twoFactor.Enabled() {
		return store.User{}, store.ErrNotFound
	}
	return user, nil
}

// apiLoginSecondFactor finishes a sign-in (POST) or gives it up (DELETE).
func (s *Server) apiLoginSecondFactor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if r.Method == http.MethodDelete {
		s.clearCookie(w, r, loginChallengeCookie)
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	var in struct {
		Code string `json:"code"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	user, err := s.pendingLogin(r)
	if store.IsNotFound(err) {
		s.clearCookie(w, r, loginChallengeCookie)
		writeJSONStatus(w, http.StatusUnauthorized, map[string]any{"error": "This sign-in has expired. Enter your password again.", "code": "login_expired"})
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !s.checkSecondFactor(w, r, user.ID, in.Code) {
		return
	}
	if err := s.issueSession(w, r, user.ID, true); err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// checkSecondFactor accepts the current code of the user's app or one of their
// recovery codes, spending whichever it was, and answers the request itself
// when neither fits. Attempts are counted per user rather than per address: only
// somebody who already has the password gets this far, and they may have many
// addresses. A user held off that way gets back in by resetting the password,
// which ends the other's challenge.
func (s *Server) checkSecondFactor(w http.ResponseWriter, r *http.Request, userID int64, code string) bool {
	gateKey := strconv.FormatInt(userID, 10)
	attemptAt := time.Now()
	if allowed, retryAfter := s.secondFactorGate.reserve(gateKey, attemptAt); !allowed {
		writeRetryAfter(w, retryAfter, "Too many wrong codes. Try again later.")
		return false
	}
	valid, err := s.spendSecondFactor(r, userID, code)
	if err != nil {
		s.secondFactorGate.refund(gateKey, attemptAt)
		s.serverError(w, r, err)
		return false
	}
	if !valid {
		writeAPIError(w, http.StatusBadRequest, wrongSecondFactorText)
		return false
	}
	s.secondFactorGate.recordSuccess(gateKey)
	return true
}

func (s *Server) spendSecondFactor(r *http.Request, userID int64, code string) (bool, error) {
	twoFactor, err := s.store.GetTwoFactor(r.Context(), userID)
	if err != nil {
		return false, err
	}
	if !twoFactor.Enabled() {
		return false, nil
	}
	if used, err := s.store.UseRecoveryCode(r.Context(), userID, auth.RecoveryCodeHash(s.masterKey, code)); err != nil || used {
		return used, err
	}
	secret, err := mmcrypto.DecryptString(s.masterKey, twoFactor.SecretEncrypted)
	if err != nil {
		return false, err
	}
	step, ok := auth.MatchTOTP(secret, code, time.Now())
	if !ok {
		return false, nil
	}
	return s.store.ClaimTwoFactorStep(r.Context(), userID, step)
}

// confirmPassword asks for the signed-in user's password again before a change
// that decides who can get into an account. A session is enough to read mail; it
// must not be enough to take the account over for good. The admin's user routes
// ask as well, or a borrowed admin session would create a second admin and
// undo the first one's password and second factor from there.
//
// Leaving the password out is accepted from a sign-in a few minutes old: a user
// provisioned through OIDC has a password nobody ever saw, and signing in again
// is the only proof they can give.
func (s *Server) confirmPassword(w http.ResponseWriter, r *http.Request, cu currentUser, password string) bool {
	if password == "" {
		if !cu.SignedInAt.IsZero() && time.Since(cu.SignedInAt) < freshSignIn {
			return true
		}
		writeAPIError(w, http.StatusBadRequest, "Enter your current password. If you do not have one, sign out, sign in again and repeat this within ten minutes.")
		return false
	}
	gateKey := strconv.FormatInt(cu.User.ID, 10)
	attemptAt := time.Now()
	if allowed, retryAfter := s.passwordConfirmGate.reserve(gateKey, attemptAt); !allowed {
		writeRetryAfter(w, retryAfter, "Too many wrong passwords. Try again later.")
		return false
	}
	ok, err := auth.VerifyPassword(cu.User.PasswordHash, password)
	if errors.Is(err, auth.ErrBusy) {
		s.passwordConfirmGate.refund(gateKey, attemptAt)
		s.passwordHashError(w, r, err)
		return false
	}
	if err != nil || !ok {
		writeAPIError(w, http.StatusBadRequest, "That is not your current password.")
		return false
	}
	s.passwordConfirmGate.recordSuccess(gateKey)
	return true
}

// revokePluginAccess ends what a user allowed apps to do through plugins. A
// session is not the only way to go on reading an account: whoever held one
// may have connected an app of their own with it, so ending the sessions ends
// this too.
func (s *Server) revokePluginAccess(ctx context.Context, userID int64) error {
	backendPlugins, err := s.enabledBackendPlugins(ctx)
	if err != nil {
		return err
	}
	for _, backendPlugin := range backendPlugins {
		if revoker, ok := backendPlugin.(plugins.UserAccessRevoker); ok {
			err = errors.Join(err, revoker.RevokeUserAccess(ctx, s, userID))
		}
	}
	return err
}

// apiProfileSecurity serves everything under /api/profile/security. All of it
// concerns the signed-in user alone; no route here takes a user id.
func (s *Server) apiProfileSecurity(w http.ResponseWriter, r *http.Request, rest string) {
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if rest == "" {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.writeSecurityState(w, r, cu, nil)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"`
		// PushEndpoint is where this device gets its notifications. It is the
		// one that stays when the others are signed out.
		PushEndpoint string `json:"push_endpoint"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	switch rest {
	case "sessions/revoke-others":
		if err := s.revokePluginAccess(r.Context(), cu.User.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
		if err := s.store.DeleteOtherSessions(r.Context(), cu.User.ID, cu.SessionHash, in.PushEndpoint); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.writeSecurityState(w, r, cu, nil)
	case "two-factor/setup":
		s.startTwoFactorSetup(w, r, cu, in.Password)
	case "two-factor/enable":
		s.enableTwoFactor(w, r, cu, in.Code, in.PushEndpoint)
	case "two-factor/disable":
		if !s.confirmPassword(w, r, cu, in.Password) || !s.checkSecondFactor(w, r, cu.User.ID, in.Code) {
			return
		}
		if err := s.store.DisableTwoFactor(r.Context(), cu.User.ID); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.writeSecurityState(w, r, cu, nil)
	case "two-factor/recovery-codes":
		if !s.confirmPassword(w, r, cu, in.Password) || !s.checkSecondFactor(w, r, cu.User.ID, in.Code) {
			return
		}
		codes, hashes, err := s.newRecoveryCodes()
		if err == nil {
			err = s.store.ReplaceRecoveryCodes(r.Context(), cu.User.ID, hashes)
		}
		if err != nil {
			s.twoFactorError(w, r, err)
			return
		}
		s.writeSecurityState(w, r, cu, map[string]any{"recovery_codes": codes})
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) startTwoFactorSetup(w http.ResponseWriter, r *http.Request, cu currentUser, password string) {
	if !s.confirmPassword(w, r, cu, password) {
		return
	}
	secret, err := auth.NewTOTPSecret()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	encrypted, err := mmcrypto.EncryptString(s.masterKey, secret)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if err := s.store.StartTwoFactorSetup(r.Context(), cu.User.ID, encrypted); err != nil {
		s.twoFactorError(w, r, err)
		return
	}
	s.writeSecurityState(w, r, cu, map[string]any{
		"secret":      secret,
		"otpauth_url": auth.TOTPURL(twoFactorIssuer, cu.User.Email, secret),
	})
}

func (s *Server) enableTwoFactor(w http.ResponseWriter, r *http.Request, cu currentUser, code, pushEndpoint string) {
	twoFactor, err := s.store.GetTwoFactor(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if twoFactor.Enabled() || twoFactor.SecretEncrypted == "" {
		s.twoFactorError(w, r, store.ErrTwoFactorChanged)
		return
	}
	secret, err := mmcrypto.DecryptString(s.masterKey, twoFactor.SecretEncrypted)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// No attempt limit: the secret is the caller's own, just shown to them, and
	// a wrong code here opens nothing.
	step, ok := auth.MatchTOTP(secret, code, time.Now())
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "That code does not match. Check that the clock of your phone is right and enter the current code.")
		return
	}
	if err := s.revokePluginAccess(r.Context(), cu.User.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	codes, hashes, err := s.newRecoveryCodes()
	if err == nil {
		err = s.store.EnableTwoFactor(r.Context(), cu.User.ID, twoFactor.SecretEncrypted, step, hashes, cu.SessionHash, pushEndpoint)
	}
	if err != nil {
		s.twoFactorError(w, r, err)
		return
	}
	s.writeSecurityState(w, r, cu, map[string]any{"recovery_codes": codes})
}

func (s *Server) newRecoveryCodes() (codes, hashes []string, err error) {
	codes, err = auth.NewRecoveryCodes()
	if err != nil {
		return nil, nil, err
	}
	for _, code := range codes {
		hashes = append(hashes, auth.RecoveryCodeHash(s.masterKey, code))
	}
	return codes, hashes, nil
}

func (s *Server) twoFactorError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrTwoFactorChanged) {
		writeAPIError(w, http.StatusConflict, "Two-factor sign-in was changed in the meantime. Reload the page.")
		return
	}
	s.serverError(w, r, err)
}

// writeSecurityState answers with what the security page shows, plus whatever
// one request hands out exactly once. New recovery codes are handed out even
// when the rest cannot be read: the old ones are gone by then.
func (s *Server) writeSecurityState(w http.ResponseWriter, r *http.Request, cu currentUser, once map[string]any) {
	newCodes, _ := once["recovery_codes"].([]string)
	others := 0
	twoFactor, err := s.store.GetTwoFactor(r.Context(), cu.User.ID)
	if err == nil {
		others, err = s.store.CountOtherSessions(r.Context(), cu.User.ID, cu.SessionHash)
	}
	if err != nil && newCodes == nil {
		s.serverError(w, r, err)
		return
	}
	enabled, left := twoFactor.Enabled(), 0
	if enabled {
		left = twoFactor.RecoveryCodesLeft
	}
	if err != nil {
		log.Printf("security state unread beside new recovery codes user=%d err=%v", cu.User.ID, err)
		enabled, left = true, len(newCodes)
	}
	out := map[string]any{
		"two_factor_enabled":  enabled,
		"recovery_codes_left": left,
		"other_sessions":      others,
	}
	for key, value := range once {
		out[key] = value
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, out)
}
