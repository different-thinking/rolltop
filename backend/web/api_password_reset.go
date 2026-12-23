// File overview: Password reset request and completion handlers.

package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"rolltop/backend/auth"
	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

const passwordResetFromAddressSetting = "password_reset_from_address"

func (s *Server) apiPasswordResetRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	// Throttle by client IP and target address. A reset request sends mail and
	// always answers "ok" regardless of whether the account exists, so there is
	// no failure signal to key on -- every accepted request advances the backoff,
	// which bounds both brute-force probing and mail-bombing one victim.
	gateKey := s.clientIP(r) + "\x00" + strings.ToLower(strings.TrimSpace(in.Email))
	now := time.Now()
	if allowed, retryAfter := s.passwordResetGate.reserve(gateKey, now); !allowed {
		writeRetryAfter(w, retryAfter, "Too many password reset requests. Try again later.")
		return
	}
	user, err := s.store.GetUserByEmail(r.Context(), in.Email)
	if err == nil && strings.TrimSpace(user.BackupEmail) != "" {
		if token, tokenErr := auth.NewOpaqueToken(); tokenErr == nil {
			tokenHash := mmcrypto.TokenHash(token)
			expires := time.Now().Add(45 * time.Minute)
			if createErr := s.store.CreatePasswordResetToken(r.Context(), user.ID, user.BackupEmail, tokenHash, expires); createErr == nil {
				link := s.passwordResetLink(r, token)
				// Send on a detached context so the response returns without
				// waiting on the SMTP round-trip. Blocking here would make a
				// request for a real account (which sends mail) measurably slower
				// than one for an unknown address (which does not), enumerating
				// registered addresses despite the constant "ok" body.
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
				go func() {
					defer cancel()
					_ = s.sendPasswordResetEmail(ctx, user, link, expires)
				}()
			}
		}
	}
	writeJSON(w, map[string]any{"ok": true})
}

func (s *Server) apiPasswordResetComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if len(in.Password) < 12 {
		writeAPIError(w, http.StatusBadRequest, "Password must be at least 12 characters.")
		return
	}
	// The token is looked up before the password is hashed: hashing is the
	// expensive half, and anybody can send a token that does not exist. The
	// store checks it again when it spends it.
	tokenHash := mmcrypto.TokenHash(strings.TrimSpace(in.Token))
	valid, err := s.store.PasswordResetTokenValid(r.Context(), tokenHash)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !valid {
		writeAPIError(w, http.StatusBadRequest, "Password reset link is invalid or expired.")
		return
	}
	hash, err := auth.HashPassword(in.Password)
	if err != nil {
		s.passwordHashError(w, r, err)
		return
	}
	user, err := s.store.UsePasswordResetToken(r.Context(), tokenHash, hash)
	if err != nil && !store.IsNotFound(err) {
		s.serverError(w, r, err)
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "Password reset link is invalid or expired.")
		return
	}
	if err := s.revokePluginAccess(r.Context(), user.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	secondFactor, err := s.loginUser(w, r, user.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "second_factor": secondFactor})
}

func (s *Server) passwordResetLink(r *http.Request, token string) string {
	u := url.URL{Path: "/reset-password"}
	// A configured public URL is trusted; the request Host header is not (a
	// client can set it, which would otherwise send the victim a reset link
	// pointing at an attacker-controlled origin). Fall back to the header only
	// when no public URL is configured, preserving single-host deployments.
	if base, err := url.Parse(s.publicURL); s.publicURL != "" && err == nil {
		u.Scheme = base.Scheme
		u.Host = base.Host
	} else {
		u.Scheme = "http"
		if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			u.Scheme = "https"
		}
		u.Host = r.Host
	}
	q := u.Query()
	q.Set("token", token)
	u.RawQuery = q.Encode()
	return u.String()
}

func (s *Server) sendPasswordResetEmail(ctx context.Context, user store.User, link string, expires time.Time) error {
	if s.sender == nil {
		return fmt.Errorf("password reset SMTP sender is not configured")
	}
	from, _ := s.store.GetSystemSetting(ctx, passwordResetFromAddressSetting)
	identity, smtpAccount, err := s.passwordResetSender(ctx, from)
	if err != nil {
		return err
	}
	msg := smtpclient.Message{
		From:      identity.Header,
		To:        []string{user.BackupEmail},
		Subject:   "Reset your rolltop password",
		BodyText:  passwordResetBody(user, link, expires),
		MessageID: smtpclient.NewMessageID(identity.Email),
		Date:      time.Now(),
	}
	_, err = s.sender.Send(ctx, smtpEnvelopeForIdentity(identity, smtpAccount), msg)
	return err
}

func passwordResetBody(user store.User, link string, expires time.Time) string {
	return fmt.Sprintf("A password reset was requested for %s.\n\nUse this link to choose a new rolltop password:\n%s\n\nThis link expires at %s. If you did not request this, ignore this email.", user.Email, link, expires.Format(time.RFC1123Z))
}

func (s *Server) passwordResetSender(ctx context.Context, from string) (composeIdentity, store.SMTPAccount, error) {
	from = store.NormalizeContactEmail(from)
	users, err := s.store.ListUsers(ctx)
	if err != nil {
		return composeIdentity{}, store.SMTPAccount{}, err
	}
	if from != "" {
		for _, user := range users {
			if store.NormalizeContactEmail(user.Email) != from {
				if !s.userHasIdentityEmail(ctx, user, from) {
					continue
				}
			}
			identity, account, err := s.passwordResetSenderForUser(ctx, user, from)
			if err == nil {
				return identity, account, nil
			}
		}
		return composeIdentity{}, store.SMTPAccount{}, fmt.Errorf("no SMTP identity is configured for password reset From address")
	}
	for _, user := range users {
		if !user.IsAdmin {
			continue
		}
		identity, account, err := s.passwordResetSenderForUser(ctx, user, store.NormalizeContactEmail(user.Email))
		if err == nil {
			return identity, account, nil
		}
	}
	for _, user := range users {
		if !user.IsAdmin {
			continue
		}
		identity, account, err := s.passwordResetSenderForUser(ctx, user, "")
		if err == nil {
			return identity, account, nil
		}
	}
	return composeIdentity{}, store.SMTPAccount{}, fmt.Errorf("no admin SMTP identity is configured for password resets")
}

func (s *Server) userHasIdentityEmail(ctx context.Context, user store.User, email string) bool {
	for _, identity := range s.composeIdentityChoices(ctx, currentUser{User: user}) {
		if store.NormalizeContactEmail(identity.Email) == email {
			return true
		}
	}
	return false
}

func (s *Server) passwordResetSenderForUser(ctx context.Context, user store.User, from string) (composeIdentity, store.SMTPAccount, error) {
	for _, identity := range s.composeIdentityChoices(ctx, currentUser{User: user}) {
		if from != "" && store.NormalizeContactEmail(identity.Email) != from {
			continue
		}
		account, err := s.smtpAccountForIdentity(ctx, user.ID, identity)
		if err == nil {
			return identity, account, nil
		}
	}
	return composeIdentity{}, store.SMTPAccount{}, store.ErrNotFound
}
