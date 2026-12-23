// File overview: Second-factor state of a user and the sessions it guards.

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrTwoFactorChanged is returned when second-factor state is no longer what
// the caller decided on, such as a setup another tab has replaced.
var ErrTwoFactorChanged = errors.New("two-factor state has changed")

// TwoFactor is one user's authenticator app. EnabledAt is zero while the setup
// has been started and no code has confirmed it yet; it guards nothing then.
type TwoFactor struct {
	UserID            int64
	SecretEncrypted   string
	EnabledAt         time.Time
	RecoveryCodesLeft int
}

func (t TwoFactor) Enabled() bool { return !t.EnabledAt.IsZero() }

// GetTwoFactor returns the user's second factor, or an empty one when none was
// ever set up. An error must never be read as "none": that would let a login
// through on a database hiccup.
func (s *Store) GetTwoFactor(ctx context.Context, userID int64) (TwoFactor, error) {
	out := TwoFactor{UserID: userID}
	var enabledAt int64
	err := s.db.QueryRowContext(ctx, `SELECT t.secret_encrypted, t.enabled_at,
			(SELECT COUNT(*) FROM user_recovery_codes c WHERE c.user_id = t.user_id)
		FROM user_totp t WHERE t.user_id = ?`, userID).Scan(&out.SecretEncrypted, &enabledAt, &out.RecoveryCodesLeft)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return TwoFactor{}, err
	}
	if enabledAt > 0 {
		out.EnabledAt = unixTime(enabledAt)
	}
	return out, nil
}

// TwoFactorUserIDs names the users with a confirmed second factor.
func (s *Store) TwoFactorUserIDs(ctx context.Context) (map[int64]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM user_totp WHERE enabled_at > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// StartTwoFactorSetup stores a secret nobody has confirmed yet, replacing an
// earlier unconfirmed one. A confirmed one is never replaced this way.
func (s *Store) StartTwoFactorSetup(ctx context.Context, userID int64, secretEncrypted string) error {
	result, err := s.db.ExecContext(ctx, `INSERT INTO user_totp (user_id, secret_encrypted, enabled_at, last_used_step, created_at)
		VALUES (?, ?, 0, 0, ?)
		ON CONFLICT (user_id) DO UPDATE SET secret_encrypted = excluded.secret_encrypted, last_used_step = 0, created_at = excluded.created_at
		WHERE user_totp.enabled_at = 0`, userID, secretEncrypted, nowUnix())
	return requireTwoFactorRow(result, err)
}

// EnableTwoFactor confirms the secret the caller checked a code against, stores
// the recovery codes and signs out every device but the one doing this: whoever
// else is signed in got in without the second factor.
func (s *Store) EnableTwoFactor(ctx context.Context, userID int64, secretEncrypted string, step int64, recoveryHashes []string, keepSessionHash, keepPushEndpoint string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// Against CreateSessionWithoutSecondFactor.
		var id int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM users WHERE id = ? FOR UPDATE`, userID).Scan(&id); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE user_totp SET enabled_at = ?, last_used_step = ?
			WHERE user_id = ? AND enabled_at = 0 AND secret_encrypted = ?`, nowUnix(), step, userID, secretEncrypted)
		if err := requireTwoFactorRow(result, err); err != nil {
			return err
		}
		if err := replaceRecoveryCodes(ctx, tx, userID, recoveryHashes); err != nil {
			return err
		}
		return endUserAccess(ctx, tx, userID, keepSessionHash, keepPushEndpoint)
	})
}

// ClaimTwoFactorStep records a code's time step as used and reports whether it
// still was unused. The comparison and the write are one statement, so one code
// cannot sign in twice however close together it is sent.
func (s *Store) ClaimTwoFactorStep(ctx context.Context, userID, step int64) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE user_totp SET last_used_step = ?
		WHERE user_id = ? AND enabled_at > 0 AND last_used_step < ?`, step, userID, step)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// UseRecoveryCode spends one recovery code and reports whether it was there.
func (s *Store) UseRecoveryCode(ctx context.Context, userID int64, codeHash string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ? AND code_hash = ?`, userID, codeHash)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// ReplaceRecoveryCodes gives a user with a confirmed second factor a new set.
func (s *Store) ReplaceRecoveryCodes(ctx context.Context, userID int64, recoveryHashes []string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM user_totp WHERE user_id = ? AND enabled_at > 0 FOR UPDATE`, userID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTwoFactorChanged
		}
		if err != nil {
			return err
		}
		return replaceRecoveryCodes(ctx, tx, userID, recoveryHashes)
	})
}

// DisableTwoFactor removes the second factor and its recovery codes.
func (s *Store) DisableTwoFactor(ctx context.Context, userID int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM user_totp WHERE user_id = ?`, userID)
		return err
	})
}

// CountOtherSessions counts where else a user is signed in.
func (s *Store) CountOtherSessions(ctx context.Context, userID int64, currentHash string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE user_id = ? AND token_hash <> ? AND expires_at > ?`, userID, currentHash, nowUnix()).Scan(&n)
	return n, err
}

// DeleteOtherSessions signs a user out everywhere but on the device that holds
// the named session and push endpoint.
func (s *Store) DeleteOtherSessions(ctx context.Context, userID int64, currentHash, currentPushEndpoint string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		return endUserAccess(ctx, tx, userID, currentHash, currentPushEndpoint)
	})
}

// endUserAccess ends a user's sessions and the push endpoints beside them, but
// for the one of each it is told to keep. The two go together: a push names the
// sender and the subject and needs no session, so a lost device would go on
// showing mail after it was signed out. A device that signs in again registers
// its endpoint again.
func endUserAccess(ctx context.Context, tx *sql.Tx, userID int64, keepSessionHash, keepPushEndpoint string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND token_hash <> ?`, userID, keepSessionHash); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM web_push_subscriptions WHERE user_id = ? AND endpoint <> ?`, userID, keepPushEndpoint)
	return err
}

func (s *Store) inTx(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := work(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func replaceRecoveryCodes(ctx context.Context, tx *sql.Tx, userID int64, hashes []string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM user_recovery_codes WHERE user_id = ?`, userID); err != nil {
		return err
	}
	for _, hash := range hashes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO user_recovery_codes (user_id, code_hash, created_at) VALUES (?, ?, ?)`, userID, hash, nowUnix()); err != nil {
			return err
		}
	}
	return nil
}

func requireTwoFactorRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrTwoFactorChanged
	}
	return nil
}
