// File overview: Which sends a browser asked for have already left. A send names
// itself (web.composeSubmissionID), and the name is claimed here before the mail
// is offered to the SMTP server, so asking again after a lost answer - from the
// outbox a phone keeps, a day and a server restart later - finds the first
// send instead of mailing the message a second time.

package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Compose submission states.
const (
	// ComposeSubmissionSending is a send that was started. Outside the request
	// doing it, it means that nobody knows whether the mail left.
	ComposeSubmissionSending = "sending"
	// ComposeSubmissionSent is a send the SMTP server accepted.
	ComposeSubmissionSent = "sent"
)

// ComposeSubmission is what is known about one named send.
type ComposeSubmission struct {
	MessageIDHeader string
	State           string
}

func composeSubmissionScope(userID int64, submissionID string) error {
	if userID <= 0 || strings.TrimSpace(submissionID) == "" {
		return errors.New("invalid compose submission scope")
	}
	return nil
}

// ClaimComposeSubmission records that a named send is about to be offered to the
// SMTP server. It answers false when that name was claimed before, and the
// caller must not send then.
func (s *Store) ClaimComposeSubmission(ctx context.Context, userID int64, submissionID, messageIDHeader string) (bool, error) {
	if err := composeSubmissionScope(userID, submissionID); err != nil {
		return false, err
	}
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return false, err
	}
	now := nowUnix()
	res, err := db.ExecContext(ctx, `INSERT INTO compose_submissions (user_id, submission_id, message_id_header, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, submission_id) DO NOTHING`, userID, submissionID, messageIDHeader, ComposeSubmissionSending, now, now)
	if err != nil {
		return false, err
	}
	claimed, err := res.RowsAffected()
	return claimed == 1, err
}

// MarkComposeSubmissionSent records that the SMTP server accepted a named send.
func (s *Store) MarkComposeSubmissionSent(ctx context.Context, userID int64, submissionID string) error {
	if err := composeSubmissionScope(userID, submissionID); err != nil {
		return err
	}
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE compose_submissions SET state = ?, updated_at = ?
		WHERE user_id = ? AND submission_id = ?`, ComposeSubmissionSent, nowUnix(), userID, submissionID)
	return err
}

// ReleaseComposeSubmission gives a name back after a send that certainly did not
// deliver anything, so the same request may be tried again.
func (s *Store) ReleaseComposeSubmission(ctx context.Context, userID int64, submissionID string) error {
	if err := composeSubmissionScope(userID, submissionID); err != nil {
		return err
	}
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM compose_submissions
		WHERE user_id = ? AND submission_id = ? AND state = ?`, userID, submissionID, ComposeSubmissionSending)
	return err
}

// GetComposeSubmission returns what became of a named send, or ErrNotFound when
// nothing under that name was ever offered to an SMTP server.
func (s *Store) GetComposeSubmission(ctx context.Context, userID int64, submissionID string) (ComposeSubmission, error) {
	if err := composeSubmissionScope(userID, submissionID); err != nil {
		return ComposeSubmission{}, err
	}
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return ComposeSubmission{}, err
	}
	var out ComposeSubmission
	err = db.QueryRowContext(ctx, `SELECT message_id_header, state FROM compose_submissions
		WHERE user_id = ? AND submission_id = ?`, userID, submissionID).Scan(&out.MessageIDHeader, &out.State)
	if errors.Is(err, sql.ErrNoRows) {
		return ComposeSubmission{}, ErrNotFound
	}
	return out, err
}
