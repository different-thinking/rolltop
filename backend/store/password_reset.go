// File overview: Password reset token and small system setting persistence.

package store

import (
	"context"
	"database/sql"
	"os"
	"time"
)

func (s *Store) GetSystemSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = ?`, key).Scan(&value)
	return value, err
}

func (s *Store) SetSystemSetting(ctx context.Context, key, value string) error {
	ts := nowUnix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO system_settings (key, value, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, ts, ts)
	return err
}

// CreatePasswordResetToken records a token for a link that goes to sentTo, and
// answers ErrNotFound when that is no longer the user's recovery address. The
// lock on the user's row puts this before or after a change of the address,
// never beside it: before, the change ends the token; after, there is none.
func (s *Store) CreatePasswordResetToken(ctx context.Context, userID int64, sentTo, tokenHash string, expiresAt time.Time) error {
	if userID == 0 || tokenHash == "" {
		return ErrNotFound
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO password_reset_tokens (user_id, token_hash, expires_at, created_at)
		SELECT id, CAST(? AS TEXT), CAST(? AS BIGINT), CAST(? AS BIGINT) FROM users WHERE id = ? AND backup_email = ? FOR SHARE`,
		tokenHash, expiresAt.UTC().Unix(), nowUnix(), userID, sentTo)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}

// PasswordResetTokenValid reports whether a token could still be spent. It is a
// question, not a claim: UsePasswordResetToken decides.
func (s *Store) PasswordResetTokenValid(ctx context.Context, tokenHash string) (bool, error) {
	var valid bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM password_reset_tokens WHERE token_hash = ? AND used_at = 0 AND expires_at > ?)`, tokenHash, nowUnix()).Scan(&valid)
	return valid, err
}

// UsePasswordResetToken spends a token on a new password and ends every session
// of its user. The update that marks the token used is what claims it, so two
// requests with one token cannot both set a password, and a user's other open
// tokens are spent with it: they were asked for before this password existed.
func (s *Store) UsePasswordResetToken(ctx context.Context, tokenHash, passwordHash string) (User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	rollback := func() (User, error) {
		_ = tx.Rollback()
		return User{}, err
	}
	var userID int64
	ts := nowUnix()
	err = tx.QueryRowContext(ctx, `UPDATE password_reset_tokens SET used_at = ? WHERE token_hash = ? AND used_at = 0 AND expires_at > ? RETURNING user_id`, ts, tokenHash, ts).Scan(&userID)
	if err != nil {
		return rollback()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, updated_at = ? WHERE id = ?`, passwordHash, ts, userID); err != nil {
		return rollback()
	}
	if err = spendPasswordResetTokens(ctx, tx, userID); err != nil {
		return rollback()
	}
	if err = endUserAccess(ctx, tx, userID, "", ""); err != nil {
		return rollback()
	}
	if err = tx.Commit(); err != nil {
		return User{}, err
	}
	return s.GetUserByID(ctx, userID)
}

// spendPasswordResetTokens ends every reset link a user has not used yet.
func spendPasswordResetTokens(ctx context.Context, tx *sql.Tx, userID int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE password_reset_tokens SET used_at = ? WHERE user_id = ? AND used_at = 0`, nowUnix(), userID)
	return err
}

func (s *Store) DeleteUser(ctx context.Context, userID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	// The row cascade takes the database side; the tenant's own directory —
	// raw .eml blobs and the Bleve index over their text — is not in the
	// database and has to be removed here. Leaving it behind keeps mail the
	// admin believes destroyed readable to anyone with volume access, and
	// nothing else in the tree ever revisits it: the retention loops iterate
	// ServiceableUsers, which no longer lists this user.
	if dir := s.UserDataDir(userID); dir != "" {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	}
	return nil
}
