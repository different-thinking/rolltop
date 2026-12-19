// File overview: Tenant-scoped rows for relay rules and the ledger of what each
// rule forwarded.

package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

const ruleColumns = `id, user_id, name, enabled, imap_host, imap_port, imap_use_tls,
	username, encrypted_password, mailbox, smtp_host, smtp_port, smtp_use_tls,
	smtp_username, encrypted_smtp_password, from_name, from_address, forward_to,
	relay_token, source_uidvalidity, last_source_uid, watch_started_at,
	recover_from, recover_until_uid, state, last_error,
	last_checked_at, last_forwarded_at, next_retry_at, forwarded_total,
	failed_total, notify_failures, failing_since, notified_problem,
	created_at, updated_at`

// Ledger statuses. Every status but retrying is terminal: the rule has decided
// on the message and will not look at it again.
const (
	statusSent     = "sent"
	statusFailed   = "failed"
	statusSkipped  = "skipped"
	statusRetrying = "retrying"
)

type rule struct {
	ID                    int64
	UserID                int64
	Name                  string
	Enabled               bool
	IMAPHost              string
	IMAPPort              int
	IMAPUseTLS            bool
	Username              string
	EncryptedPassword     string
	Mailbox               string
	SMTPHost              string
	SMTPPort              int
	SMTPUseTLS            bool
	SMTPUsername          string // empty: the IMAP login sends too
	EncryptedSMTPPassword string
	FromName              string
	FromAddress           string
	ForwardTo             string
	RelayToken            string
	SourceUIDValidity     uint32
	LastSourceUID         uint32
	WatchStartedAt        time.Time
	RecoverFrom           time.Time // zero: no renumbering left to recover
	RecoverUntilUID       uint32
	State                 string
	LastError             string
	LastCheckedAt         time.Time
	LastForwardedAt       time.Time
	NextRetryAt           time.Time
	ForwardedTotal        int64
	FailedTotal           int64
	NotifyFailures        bool
	FailingSince          time.Time // zero while passes succeed
	NotifiedProblem       string    // the rule-level problem already mailed
	CreatedAt             time.Time
	UpdatedAt             time.Time
}

type ledgerEntry struct {
	ID           int64  `json:"id"`
	SourceUID    uint32 `json:"source_uid"`
	MessageID    string `json:"message_id"`
	OriginalFrom string `json:"original_from"`
	Subject      string `json:"subject"`
	SizeBytes    int64  `json:"size_bytes"`
	Status       string `json:"status"`
	Attempts     int    `json:"attempts"`
	Error        string `json:"error"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

type rowScanner interface {
	Scan(...any) error
}

func scanRule(row rowScanner) (rule, error) {
	var out rule
	var enabled, imapTLS, smtpTLS, notify int
	var checked, forwarded, retry, created, updated, watchStarted, recoverFrom, failingSince int64
	err := row.Scan(
		&out.ID, &out.UserID, &out.Name, &enabled, &out.IMAPHost, &out.IMAPPort, &imapTLS,
		&out.Username, &out.EncryptedPassword, &out.Mailbox, &out.SMTPHost, &out.SMTPPort, &smtpTLS,
		&out.SMTPUsername, &out.EncryptedSMTPPassword, &out.FromName, &out.FromAddress, &out.ForwardTo,
		&out.RelayToken, &out.SourceUIDValidity, &out.LastSourceUID, &watchStarted,
		&recoverFrom, &out.RecoverUntilUID, &out.State, &out.LastError,
		&checked, &forwarded, &retry, &out.ForwardedTotal,
		&out.FailedTotal, &notify, &failingSince, &out.NotifiedProblem,
		&created, &updated,
	)
	out.NotifyFailures = notify != 0
	out.FailingSince = unixTime(failingSince)
	out.Enabled = enabled != 0
	out.IMAPUseTLS = imapTLS != 0
	out.SMTPUseTLS = smtpTLS != 0
	out.LastCheckedAt = unixTime(checked)
	out.LastForwardedAt = unixTime(forwarded)
	out.NextRetryAt = unixTime(retry)
	out.WatchStartedAt = unixTime(watchStarted)
	out.RecoverFrom = unixTime(recoverFrom)
	out.CreatedAt = unixTime(created)
	out.UpdatedAt = unixTime(updated)
	return out, err
}

func getRule(ctx context.Context, db *sql.DB, userID, ruleID int64) (rule, error) {
	if userID <= 0 || ruleID <= 0 {
		return rule{}, sql.ErrNoRows
	}
	return scanRule(db.QueryRowContext(ctx, `SELECT `+ruleColumns+`
		FROM plugin_forward_relay_rules WHERE user_id = ? AND id = ?`, userID, ruleID))
}

func listRules(ctx context.Context, db *sql.DB, userID int64, enabledOnly bool) ([]rule, error) {
	query := `SELECT ` + ruleColumns + ` FROM plugin_forward_relay_rules WHERE user_id = ?`
	if enabledOnly {
		query += ` AND enabled = 1`
	}
	query += ` ORDER BY lower(name), id`
	rows, err := db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]rule, 0)
	for rows.Next() {
		item, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func insertRule(ctx context.Context, db *sql.DB, item rule) (rule, error) {
	now := time.Now().UTC().Unix()
	err := db.QueryRowContext(ctx, `INSERT INTO plugin_forward_relay_rules
		(user_id, name, enabled, imap_host, imap_port, imap_use_tls, username,
		 encrypted_password, mailbox, smtp_host, smtp_port, smtp_use_tls, smtp_username,
		 encrypted_smtp_password, from_name, from_address, forward_to, relay_token,
		 source_uidvalidity, last_source_uid, watch_started_at, state, last_checked_at,
		 notify_failures, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`,
		item.UserID, item.Name, boolInt(item.Enabled), item.IMAPHost, item.IMAPPort, boolInt(item.IMAPUseTLS),
		item.Username, item.EncryptedPassword, item.Mailbox, item.SMTPHost, item.SMTPPort,
		boolInt(item.SMTPUseTLS), item.SMTPUsername, item.EncryptedSMTPPassword, item.FromName,
		item.FromAddress, item.ForwardTo, item.RelayToken, item.SourceUIDValidity, item.LastSourceUID,
		now, stateFor(item.Enabled), unixOrZero(item.LastCheckedAt), boolInt(item.NotifyFailures), now, now).Scan(&item.ID)
	if err != nil {
		return rule{}, err
	}
	return getRule(ctx, db, item.UserID, item.ID)
}

// updateRule writes an edited rule. A rule whose source changed starts over
// from the position the save just read: the ledger of the old source says
// nothing about the new one, and mail already in the new one is not forwarded.
// errRuleChanged reports a save made from a copy of the rule that another save
// has since replaced.
var errRuleChanged = errors.New("rule changed since it was read")

func updateRule(ctx context.Context, db *sql.DB, expected, item rule, sourceChanged bool) (rule, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return rule{}, err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Unix()
	res, err := tx.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		name = ?, enabled = ?, imap_host = ?, imap_port = ?, imap_use_tls = ?, username = ?,
		encrypted_password = ?, mailbox = ?, smtp_host = ?, smtp_port = ?, smtp_use_tls = ?,
		smtp_username = ?, encrypted_smtp_password = ?, from_name = ?, from_address = ?,
		forward_to = ?, notify_failures = ?, state = ?, last_error = '', next_retry_at = 0,
		failing_since = 0, notified_problem = '', updated_at = ?
		WHERE user_id = ? AND id = ?
		  AND imap_host = ? AND imap_port = ? AND username = ? AND mailbox = ?
		  AND encrypted_password = ? AND smtp_host = ? AND smtp_port = ?
		  AND smtp_username = ? AND encrypted_smtp_password = ?`,
		item.Name, boolInt(item.Enabled), item.IMAPHost, item.IMAPPort, boolInt(item.IMAPUseTLS),
		item.Username, item.EncryptedPassword, item.Mailbox, item.SMTPHost, item.SMTPPort,
		boolInt(item.SMTPUseTLS), item.SMTPUsername, item.EncryptedSMTPPassword, item.FromName,
		item.FromAddress, item.ForwardTo, boolInt(item.NotifyFailures), stateFor(item.Enabled), now, item.UserID, item.ID,
		// The save was decided -- source changed or not, which password to
		// keep -- against what it read. Another save in between makes that
		// decision stale, and writing it would pair one folder with another's
		// position.
		expected.IMAPHost, expected.IMAPPort, expected.Username, expected.Mailbox,
		expected.EncryptedPassword, expected.SMTPHost, expected.SMTPPort,
		expected.SMTPUsername, expected.EncryptedSMTPPassword)
	if err != nil {
		return rule{}, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err != nil {
			return rule{}, err
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_forward_relay_rules WHERE user_id = ? AND id = ?)`,
			item.UserID, item.ID).Scan(&exists); err != nil {
			return rule{}, err
		}
		if exists {
			return rule{}, errRuleChanged
		}
		return rule{}, sql.ErrNoRows
	}
	if sourceChanged {
		if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_forward_relay_messages
			WHERE user_id = ? AND rule_id = ?`, item.UserID, item.ID); err != nil {
			return rule{}, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
			source_uidvalidity = ?, last_source_uid = ?, last_checked_at = ?,
			watch_started_at = ?, recover_from = 0, recover_until_uid = 0
			WHERE user_id = ? AND id = ?`, item.SourceUIDValidity, item.LastSourceUID,
			unixOrZero(item.LastCheckedAt), now, item.UserID, item.ID); err != nil {
			return rule{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return rule{}, err
	}
	return getRule(ctx, db, item.UserID, item.ID)
}

func deleteRule(ctx context.Context, db *sql.DB, userID, ruleID int64) error {
	res, err := db.ExecContext(ctx, `DELETE FROM plugin_forward_relay_rules WHERE user_id = ? AND id = ?`, userID, ruleID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = sql.ErrNoRows
		}
		return err
	}
	return nil
}

func setRuleEnabled(ctx context.Context, db *sql.DB, userID, ruleID int64, enabled bool) error {
	res, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules
		SET enabled = ?, state = ?, last_error = '', next_retry_at = 0,
		failing_since = 0, notified_problem = '', updated_at = ?
		WHERE user_id = ? AND id = ?`, boolInt(enabled), stateFor(enabled), time.Now().UTC().Unix(), userID, ruleID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			err = sql.ErrNoRows
		}
		return err
	}
	return nil
}

// setRuleState records how the last pass went. checked is zero when the pass
// never got as far as reading the mailbox. A failed pass starts the rule's run
// of failures at now unless one is already running; a pass that worked ends it.
func setRuleState(ctx context.Context, db *sql.DB, item rule, state, message string, checked, retryAt, now time.Time) error {
	failed := 0
	if state == "retrying" {
		failed = 1
	}
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		state = ?, last_error = ?, next_retry_at = ?,
		last_checked_at = CASE WHEN ? > 0 THEN ? ELSE last_checked_at END,
		failing_since = CASE WHEN ? = 0 THEN 0 WHEN failing_since = 0 THEN ? ELSE failing_since END
		WHERE user_id = ? AND id = ? AND enabled = 1`,
		state, message, unixOrZero(retryAt), unixOrZero(checked), unixOrZero(checked),
		failed, unixOrZero(now), item.UserID, item.ID)
	return err
}

// suspendRule switches a rule off when retrying cannot help: a login the
// server refuses stays refused until the reader enters the right password.
func suspendRule(ctx context.Context, db *sql.DB, item rule, message string) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		enabled = 0, state = 'needs_credentials', last_error = ?, next_retry_at = 0, updated_at = ?
		WHERE user_id = ? AND id = ? AND enabled = 1`, message, time.Now().UTC().Unix(), item.UserID, item.ID)
	return err
}

// adoptGeneration moves a rule onto a new UIDVALIDITY. The position it had
// counts UIDs of the old generation and says nothing about the new one. The
// look back over what arrived since recoverFrom is recorded in the same write,
// so a pass that fails half way through it resumes it rather than losing it.
func adoptGeneration(ctx context.Context, db *sql.DB, item rule, uidValidity, lastUID uint32, recoverFrom time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		source_uidvalidity = ?, last_source_uid = ?, recover_from = ?, recover_until_uid = ?
		WHERE user_id = ? AND id = ?`, uidValidity, lastUID, unixOrZero(recoverFrom), lastUID, item.UserID, item.ID)
	return err
}

// finishRecovery records that every message a renumbering left to look at
// again has been decided.
func finishRecovery(ctx context.Context, db *sql.DB, item rule, uidValidity uint32) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET recover_from = 0, recover_until_uid = 0
		WHERE user_id = ? AND id = ? AND source_uidvalidity = ?`, item.UserID, item.ID, uidValidity)
	return err
}

// advancePosition moves the rule past every UID up to uid. It never moves it
// back: two passes finishing out of order must not re-open decided mail.
func advancePosition(ctx context.Context, db *sql.DB, item rule, uidValidity, uid uint32) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		last_source_uid = CASE WHEN last_source_uid < ? THEN ? ELSE last_source_uid END
		WHERE user_id = ? AND id = ? AND source_uidvalidity = ?`, uid, uid, item.UserID, item.ID, uidValidity)
	return err
}

// decidedUIDs reports which of uids this rule has already decided on in this
// generation, and how often each still-retrying one has been attempted.
func decidedUIDs(ctx context.Context, db *sql.DB, item rule, uidValidity uint32, uids []uint32) (map[uint32]bool, map[uint32]int, error) {
	decided := make(map[uint32]bool)
	attempts := make(map[uint32]int)
	if len(uids) == 0 {
		return decided, attempts, nil
	}
	lowest, highest := uids[0], uids[0]
	for _, uid := range uids {
		lowest = min(lowest, uid)
		highest = max(highest, uid)
	}
	rows, err := db.QueryContext(ctx, `SELECT source_uid, status, attempts FROM plugin_forward_relay_messages
		WHERE user_id = ? AND rule_id = ? AND source_uidvalidity = ? AND source_uid BETWEEN ? AND ?`,
		item.UserID, item.ID, uidValidity, lowest, highest)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var uid uint32
		var status string
		var tries int
		if err := rows.Scan(&uid, &status, &tries); err != nil {
			return nil, nil, err
		}
		if status == statusRetrying {
			attempts[uid] = tries
			continue
		}
		decided[uid] = true
	}
	return decided, attempts, rows.Err()
}

// decidedMessageID reports whether the rule already decided, for good, on a
// message carrying this Message-ID, under any numbering of the folder. Only
// the recovery after a UIDVALIDITY change asks: there the UIDs the ledger
// knows mean nothing any more and the header is all that is left to recognise
// a message by.
func decidedMessageID(ctx context.Context, db *sql.DB, item rule, messageID string) (bool, error) {
	if strings.TrimSpace(messageID) == "" {
		return false, nil
	}
	var found bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plugin_forward_relay_messages
		WHERE user_id = ? AND rule_id = ? AND message_id = ? AND status <> ?)`,
		item.UserID, item.ID, messageID, statusRetrying).Scan(&found)
	return found, err
}

// recordOutcome writes the rule's decision on one message and keeps the
// rule's counters in step with it, in one transaction.
func recordOutcome(ctx context.Context, db *sql.DB, item rule, uidValidity, uid uint32, summary sourceSummary, size int64, status, message string) error {
	now := time.Now().UTC().Unix()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous string
	err = tx.QueryRowContext(ctx, `SELECT status FROM plugin_forward_relay_messages
		WHERE user_id = ? AND rule_id = ? AND source_uidvalidity = ? AND source_uid = ?`,
		item.UserID, item.ID, uidValidity, uid).Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if previous != "" && previous != statusRetrying {
		// Decided already; a second pass racing the first must not count twice.
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_forward_relay_messages
		(user_id, rule_id, source_uidvalidity, source_uid, message_id, original_from, subject,
		 size_bytes, status, attempts, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT (user_id, rule_id, source_uidvalidity, source_uid) DO UPDATE SET
			message_id = excluded.message_id, original_from = excluded.original_from,
			subject = excluded.subject, size_bytes = excluded.size_bytes,
			status = excluded.status, error = excluded.error,
			attempts = plugin_forward_relay_messages.attempts + 1,
			updated_at = excluded.updated_at`,
		item.UserID, item.ID, uidValidity, uid, summary.MessageID, summary.From, summary.Subject,
		size, status, truncate(message, 500), now, now); err != nil {
		return err
	}
	sent, failed := 0, 0
	switch status {
	case statusSent:
		sent = 1
	case statusFailed:
		failed = 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET
		forwarded_total = forwarded_total + ?, failed_total = failed_total + ?,
		last_forwarded_at = CASE WHEN ? > 0 THEN ? ELSE last_forwarded_at END
		WHERE user_id = ? AND id = ?`, sent, failed, sent, now, item.UserID, item.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func recentLedger(ctx context.Context, db *sql.DB, userID, ruleID int64, limit int) ([]ledgerEntry, error) {
	if limit < 1 || limit > 200 {
		limit = 20
	}
	rows, err := db.QueryContext(ctx, `SELECT id, source_uid, message_id, original_from, subject,
		size_bytes, status, attempts, error, created_at, updated_at
		FROM plugin_forward_relay_messages WHERE user_id = ? AND rule_id = ?
		ORDER BY id DESC LIMIT ?`, userID, ruleID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ledgerEntry, 0)
	for rows.Next() {
		var entry ledgerEntry
		if err := rows.Scan(&entry.ID, &entry.SourceUID, &entry.MessageID, &entry.OriginalFrom,
			&entry.Subject, &entry.SizeBytes, &entry.Status, &entry.Attempts, &entry.Error,
			&entry.CreatedAt, &entry.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

// pruneLedger forgets decisions older than ledgerRetention. The rule's
// position already keeps it from reading those UIDs again; the rows only
// served the history and the recovery that follows a UIDVALIDITY change.
func pruneLedger(ctx context.Context, db *sql.DB, item rule, now time.Time) error {
	_, err := db.ExecContext(ctx, `DELETE FROM plugin_forward_relay_messages
		WHERE user_id = ? AND rule_id = ? AND status <> ? AND updated_at < ?`,
		item.UserID, item.ID, statusRetrying, now.Add(-ledgerRetention).Unix())
	return err
}

func newRelayToken() (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func stateFor(enabled bool) string {
	if enabled {
		return "queued"
	}
	return "paused"
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func unixTime(value int64) time.Time {
	if value <= 0 {
		return time.Time{}
	}
	return time.Unix(value, 0).UTC()
}

func unixOrZero(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().Unix()
}
