// File overview: Mail the destination refuses. The position of a routine moves
// only over messages it is done with. A refused one stays open in front of it
// while the mail behind it is copied, and is left out on three conditions: it was
// refused again and again over an hour, for a reason that is not the state of the
// destination, and the destination took other mail between its last two refusals.
// The last one is what tells a bad message from a destination that takes nothing,
// whatever its server calls that. What was refused is recorded and shown.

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
	// refusalPause keeps runs that follow each other closely, as they do when
	// mail arrives, from offering a refused message every time. Every offer
	// downloads it again.
	refusalPause = pollInterval - time.Minute
	// refusalRest is the pause once only other mail getting through could still
	// decide about a message.
	refusalRest = 6 * time.Hour
	// maxOpenRefusals ends the search for a message the destination takes, once
	// so many were refused with none accepted in between.
	maxOpenRefusals  = 100
	shownRefusals    = 50
	refusalTextLimit = 300
)

// errDestinationTakesNothing stops a routine at maxOpenRefusals.
var errDestinationTakesNothing = errors.New("the destination refused every message it was offered")

type refusalView struct {
	Sender      string `json:"sender"`
	Subject     string `json:"subject"`
	MessageDate int64  `json:"message_date"`
	SizeBytes   int64  `json:"size_bytes"`
	Reason      string `json:"reason"`
	// SkippedAt is 0 while the message still waits to be taken or left out.
	SkippedAt int64 `json:"skipped_at"`
}

// openRefusal is a message that still waits to be taken or left out.
type openRefusal struct {
	attempts    int
	first, last int64
}

func (r openRefusal) ripe() bool {
	return r.attempts >= refusalAttempts && r.last-r.first >= int64(refusalPeriod/time.Second)
}

// refusals is what a run knows about the open refusals of its source folder.
type refusals struct {
	db          *sql.DB
	item        routine
	uidValidity uint32
	open        map[uint32]openRefusal
	// accepted is when the destination last took a message.
	accepted int64
}

// loadRefusals reads the open refusals and drops those of mail the source no
// longer holds, or they would keep the position where it is for good.
func loadRefusals(ctx context.Context, db *sql.DB, item routine, uidValidity uint32, uids []uint32) (*refusals, error) {
	r := &refusals{db: db, item: item, uidValidity: uidValidity, open: map[uint32]openRefusal{}}
	rows, err := db.QueryContext(ctx, `SELECT source_uidvalidity, source_uid, attempts, first_refused_at, last_refused_at
		FROM plugin_remote_imap_sync_refusals WHERE user_id = ? AND routine_id = ? AND skipped_at = 0`, item.UserID, item.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type key struct{ validity, uid uint32 }
	var gone []key
	for rows.Next() {
		var at key
		var one openRefusal
		if err := rows.Scan(&at.validity, &at.uid, &one.attempts, &one.first, &one.last); err != nil {
			return nil, err
		}
		if at.validity == uidValidity && slices.Contains(uids, at.uid) {
			r.open[at.uid] = one
		} else {
			gone = append(gone, at)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, at := range gone {
		if _, err := db.ExecContext(ctx, `DELETE FROM plugin_remote_imap_sync_refusals
			WHERE user_id = ? AND routine_id = ? AND source_uidvalidity = ? AND source_uid = ? AND skipped_at = 0`,
			item.UserID, item.ID, at.validity, at.uid); err != nil {
			return nil, err
		}
	}
	return r, db.QueryRowContext(ctx, `SELECT COALESCE(MAX(copied_at), 0) FROM plugin_remote_imap_sync_messages
		WHERE user_id = ? AND routine_id = ? AND status = 'transferred'`, item.UserID, item.ID).Scan(&r.accepted)
}

// due picks what a run has to fetch: nothing that was copied behind an open
// refusal, and no refused message before its pause is over.
func (r *refusals) due(ctx context.Context, uids []uint32, now time.Time, readerAsked bool) ([]uint32, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT source_uid FROM plugin_remote_imap_sync_messages
		WHERE user_id = ? AND routine_id = ? AND source_uidvalidity = ? AND source_uid > ?`,
		r.item.UserID, r.item.ID, r.uidValidity, r.item.LastSourceUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	handled := map[uint32]bool{}
	for rows.Next() {
		var uid uint32
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		handled[uid] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stuck := r.stuck()
	var out []uint32
	for _, uid := range uids {
		one, refused := r.open[uid]
		if handled[uid] || (stuck && !refused) {
			continue
		}
		pause := refusalPause
		if one.ripe() && r.accepted < one.last {
			pause = refusalRest
		}
		if refused && !readerAsked && now.Unix()-one.last < int64(pause/time.Second) {
			continue
		}
		out = append(out, uid)
	}
	return out, nil
}

// stuck reports that the destination refused so much, and took nothing in
// between, that offering it more mail only downloads the folder for nothing.
func (r *refusals) stuck() bool {
	if len(r.open) < maxOpenRefusals {
		return false
	}
	for _, one := range r.open {
		if r.accepted >= one.first {
			return false
		}
	}
	return true
}

func (r *refusals) took(uid uint32, at time.Time) {
	delete(r.open, uid)
	r.accepted = max(r.accepted, at.Unix())
}

// note counts one more refusal and reports whether the message is left out now.
func (r *refusals) note(ctx context.Context, message syncer.FetchedMessage, refused imapclient.AppendRefusedError, now time.Time) (bool, error) {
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
	before, again := r.open[message.UID]
	one := openRefusal{last: now.Unix()}
	if err := r.db.QueryRowContext(ctx, `INSERT INTO plugin_remote_imap_sync_refusals
		(user_id, routine_id, source_uidvalidity, source_uid, first_refused_at, last_refused_at,
		 reason, sender, subject, message_date, size_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (user_id, routine_id, source_uidvalidity, source_uid) DO UPDATE SET
			attempts = plugin_remote_imap_sync_refusals.attempts + 1,
			last_refused_at = excluded.last_refused_at, reason = excluded.reason
		RETURNING attempts, first_refused_at`,
		r.item.UserID, r.item.ID, r.uidValidity, message.UID, now.Unix(), now.Unix(), refusalText(refused.Info),
		refusalText(parsed.From), refusalText(parsed.Subject), unixOrZero(date), len(message.Raw)).Scan(&one.attempts, &one.first); err != nil {
		return false, err
	}
	if again && one.ripe() && r.accepted >= before.last {
		delete(r.open, message.UID)
		return true, nil
	}
	r.open[message.UID] = one
	return false, nil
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
	case errors.Is(err, errDestinationTakesNothing):
		return "The destination refuses every message. Its answers are listed here."
	case !errors.As(err, &refused):
		return ""
	case refused.Full():
		return "The destination mailbox is full. Copying goes on once it has room again."
	default:
		return "The destination does not take mail right now."
	}
}
