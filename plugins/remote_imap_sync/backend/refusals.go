// File overview: Mail the destination refuses. The position of a routine moves
// only over messages it is done with, so one the destination never takes would
// hold up everything behind it. It is left out instead, on three conditions: it
// was refused again and again over an hour, for a reason that is not the state
// of the destination, and the destination then took a later message. The last one
// is what tells a bad message from a destination that takes nothing, whatever
// its server calls that. What was left out is recorded and shown.

package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"slices"
	"time"

	"rolltop/backend/imapclient"
	"rolltop/backend/mailparse"
	"rolltop/backend/syncer"
)

const (
	refusalAttempts = 5
	refusalPeriod   = time.Hour
	// maxRefusedInARow bounds how many messages one run offers in search of one
	// the destination takes.
	maxRefusedInARow = 10
	// refusalRest is how long a refused message with nothing new behind it is
	// left alone. Every offer downloads it again.
	refusalRest      = 6 * time.Hour
	shownRefusals    = 50
	refusalTextLimit = 300
)

// refusedMessage is a message that was refused often enough and is left out as
// soon as the destination takes a later one.
type refusedMessage struct {
	uid                 uint32
	fingerprint, marker string
}

type refusalView struct {
	Sender      string `json:"sender"`
	Subject     string `json:"subject"`
	MessageDate int64  `json:"message_date"`
	SizeBytes   int64  `json:"size_bytes"`
	Reason      string `json:"reason"`
	// SkippedAt is 0 while the message still waits to be taken or left out.
	SkippedAt int64 `json:"skipped_at"`
}

// settleRefusals drops the open refusals of mail the source no longer holds, or
// they would keep the position where it is for good. It reports whether a run
// would do nothing but offer refused mail again that was offered not long ago.
func settleRefusals(ctx context.Context, db *sql.DB, item routine, uidValidity uint32, uids []uint32, now time.Time) (bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT source_uidvalidity, source_uid,
			attempts >= ? AND last_refused_at - first_refused_at >= ? AND last_refused_at > ?
		FROM plugin_remote_imap_sync_refusals WHERE user_id = ? AND routine_id = ? AND skipped_at = 0`,
		refusalAttempts, int64(refusalPeriod/time.Second), now.Add(-refusalRest).Unix(), item.UserID, item.ID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type refusal struct{ validity, uid uint32 }
	var open []refusal
	known := map[uint32]bool{}
	for rows.Next() {
		var one refusal
		var resting bool
		if err := rows.Scan(&one.validity, &one.uid, &resting); err != nil {
			return false, err
		}
		open = append(open, one)
		known[one.uid] = resting
	}
	if err := rows.Err(); err != nil || len(open) == 0 {
		return false, err
	}
	for _, one := range open {
		if one.validity == uidValidity && slices.Contains(uids, one.uid) {
			continue
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM plugin_remote_imap_sync_refusals
			WHERE user_id = ? AND routine_id = ? AND source_uidvalidity = ? AND source_uid = ? AND skipped_at = 0`,
			item.UserID, item.ID, one.validity, one.uid); err != nil {
			return false, err
		}
		known[one.uid] = false
	}
	for _, uid := range uids {
		if known[uid] {
			continue
		}
		// Mail behind a refused message is offered again and may be done already.
		var handled bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM plugin_remote_imap_sync_messages
			WHERE user_id = ? AND routine_id = ? AND source_uidvalidity = ? AND source_uid = ?)`,
			item.UserID, item.ID, uidValidity, uid).Scan(&handled); err != nil || !handled {
			return false, err
		}
	}
	return true, nil
}

// noteRefusal counts one more refusal and reports whether that was enough.
func noteRefusal(ctx context.Context, db *sql.DB, item routine, uidValidity uint32, message syncer.FetchedMessage, refused imapclient.AppendRefusedError, now time.Time) (bool, error) {
	// The header is all the record needs; a body can be as large as mail gets.
	header := message.Raw
	for _, end := range []string{"\r\n\r\n", "\n\n"} {
		if at := bytes.Index(header, []byte(end)); at >= 0 {
			header = header[:at+len(end)]
			break
		}
	}
	parsed, err := mailparse.Parse(header)
	if err != nil {
		// Nothing a mail server refuses has to be readable.
		parsed = mailparse.ParsedMessage{}
	}
	date := message.InternalDate
	if date.IsZero() {
		date = parsed.Date
	}
	var attempts int
	var first int64
	err = db.QueryRowContext(ctx, `INSERT INTO plugin_remote_imap_sync_refusals
		(user_id, routine_id, source_uidvalidity, source_uid, first_refused_at, last_refused_at,
		 reason, sender, subject, message_date, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, routine_id, source_uidvalidity, source_uid) DO UPDATE SET
			attempts = plugin_remote_imap_sync_refusals.attempts + 1,
			last_refused_at = excluded.last_refused_at, reason = excluded.reason
		RETURNING attempts, first_refused_at`,
		item.UserID, item.ID, uidValidity, message.UID, now.Unix(), now.Unix(), refusalText(refused.Info),
		refusalText(parsed.From), refusalText(parsed.Subject), unixOrZero(date), len(message.Raw)).Scan(&attempts, &first)
	return attempts >= refusalAttempts && now.Unix()-first >= int64(refusalPeriod/time.Second), err
}

func refusalText(value string) string {
	runes := []rune(mailparse.SanitizeText(value))
	if len(runes) > refusalTextLimit {
		return string(runes[:refusalTextLimit]) + "…"
	}
	return string(runes)
}

// listRefusals lists what the destination refused, what still waits first, and
// how much there is.
func listRefusals(ctx context.Context, db *sql.DB, userID, routineID int64) ([]refusalView, int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT sender, subject, message_date, size_bytes, reason, skipped_at, COUNT(*) OVER ()
		FROM plugin_remote_imap_sync_refusals WHERE user_id = ? AND routine_id = ?
		ORDER BY skipped_at = 0 DESC, skipped_at DESC, source_uid DESC LIMIT ?`, userID, routineID, shownRefusals)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []refusalView{}
	var total int64
	for rows.Next() {
		var item refusalView
		if err := rows.Scan(&item.Sender, &item.Subject, &item.MessageDate, &item.SizeBytes, &item.Reason, &item.SkippedAt, &total); err != nil {
			return nil, 0, err
		}
		out = append(out, item)
	}
	return out, total, rows.Err()
}

// refusalMessage says what a refused append means for the routine, or "".
func refusalMessage(err error) string {
	var refused imapclient.AppendRefusedError
	switch {
	case !errors.As(err, &refused):
		return ""
	case refused.Full():
		return "The destination mailbox is full. Copying goes on once it has room again."
	case refused.NotTheMessage():
		return "The destination does not take mail right now."
	default:
		return "The destination refuses a message. If it keeps refusing it but takes later mail, the message is left out and listed here."
	}
}
