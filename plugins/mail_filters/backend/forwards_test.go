package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"rolltop/backend/store"
)

// insertMessageCopy stores a message row with a Message-ID and a blob digest of
// its own, which is what a move leaves unchanged when it creates the message in
// its destination as a new row.
func insertMessageCopy(t *testing.T, st *store.Store, db *sql.DB, userID, accountID, mailboxID, messageID int64, header, sha string) {
	t.Helper()
	ctx := context.Background()
	blob, err := st.CreateBlob(ctx, store.BlobRecord{
		UserID: userID, Kind: "message", Path: "users/x/copy-" + strconv.FormatInt(messageID, 10) + ".eml", SHA256: sha, Size: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Unix()
	if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, user_id, account_id, mailbox_id, blob_id, blob_path,
		message_id_header, in_reply_to, references_header, thread_key, subject, from_addr, to_addr, cc_addr,
		body_text, body_html, date_unix, internal_date_unix, uid, size, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, '', ?, '', '', '', 'Invoice', 'shop@example.test', '', '',
		'', '', ?, ?, ?, 10, ?, ?)`, messageID, userID, accountID, mailboxID, blob.ID, header, now, now, messageID, now, now); err != nil {
		t.Fatal(err)
	}
}

func forwardAnnotationsFor(t *testing.T, host *fakeFilterHost, userID int64, ids ...int64) map[int64][]string {
	t.Helper()
	got, err := (&mailFiltersBackend{}).MessageAnnotations(context.Background(), host, userID, ids)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64][]string{}
	for id, list := range got {
		for _, annotation := range list {
			if annotation.Kind != forwardAnnotationKind || annotation.PluginID != pluginID {
				t.Fatalf("annotation = %+v, want the filter's forward mark", annotation)
			}
			out[id] = append(out[id], annotation.Summary)
		}
	}
	return out
}

// Mail a rule forwarded carries the mark, and so does the row an archive
// creates for it -- forward-then-archive is the rule this mark is for, and the
// row it ends up as is never the row the forward was recorded against.
func TestForwardedMailIsMarkedAndKeepsTheMarkThroughAMove(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-mark@example.test")
	archive, err := st.GetOrCreateMailbox(ctx, user.ID, account.ID, "Archive")
	if err != nil {
		t.Fatal(err)
	}
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}, archiveMailboxID: archive.ID}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test", MoveRole: moveRoleArchive})
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7001, "<invoice-1@shop.example>", "digest-1")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7001, time.Now().UTC())

	if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
		t.Fatal(err)
	}
	if len(host.forwards) != 1 || len(host.movedTo) != 1 {
		t.Fatalf("forwards = %v, moves = %v, want one of each", host.forwards, host.movedTo)
	}
	marks := forwardAnnotationsFor(t, host, user.ID, 7001)
	if len(marks[7001]) != 1 || !strings.Contains(marks[7001][0], "books@example.test") || !strings.Contains(marks[7001][0], rule.Name) {
		t.Fatalf("marks = %v, want the forward named with its address and rule", marks)
	}

	// The move lands: the source row goes, the destination row arrives anew.
	if _, err := db.ExecContext(ctx, `DELETE FROM messages WHERE user_id = ? AND id = ?`, user.ID, 7001); err != nil {
		t.Fatal(err)
	}
	insertMessageCopy(t, st, db, user.ID, account.ID, archive.ID, 7002, "<invoice-1@shop.example>", "digest-1")
	if marks := forwardAnnotationsFor(t, host, user.ID, 7002); len(marks[7002]) != 1 {
		t.Fatalf("marks after the move = %v, want the archived row to keep the mark", marks)
	}
}

// The Message-ID is the sender's to choose. A different message that reuses it,
// or the same header in another of the reader's accounts, is not mail the rule
// forwarded and does not wear the mark.
func TestForwardMarkIsNotWornByMailThatOnlySharesTheMessageID(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-spoof@example.test")
	other, err := st.CreateMailAccount(ctx, store.MailAccount{
		UserID: user.ID, Email: "second@example.test", Host: "imap.example.test", Port: 993,
		Username: "second@example.test", EncryptedPassword: "secret", UseTLS: true, Mailbox: "*",
	})
	if err != nil {
		t.Fatal(err)
	}
	otherInbox, err := st.GetOrCreateMailbox(ctx, user.ID, other.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test"})
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7101, "<shared@shop.example>", "digest-real")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7101, time.Now().UTC())
	if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
		t.Fatal(err)
	}
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7102, "<shared@shop.example>", "digest-forged")
	insertMessageCopy(t, st, db, user.ID, other.ID, otherInbox.ID, 7103, "<shared@shop.example>", "digest-real")

	marks := forwardAnnotationsFor(t, host, user.ID, 7101, 7102, 7103)
	if len(marks[7101]) != 1 {
		t.Fatalf("marks = %v, want the forwarded message marked", marks)
	}
	if len(marks[7102]) != 0 || len(marks[7103]) != 0 {
		t.Fatalf("marks = %v, want neither the forged copy nor the other account's copy marked", marks)
	}
}

// A forward that never happened leaves no mark: the rule matched mail already
// in the mailbox and forwards new mail only.
func TestSkippedForwardLeavesNoMark(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-skip@example.test")
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test", ForwardNewOnly: true})
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7201, "<old@shop.example>", "digest-old")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7201, time.Now().UTC().Add(-90*24*time.Hour))
	if _, err := evaluateRule(ctx, host, db, rule, &msg, backfillPass(), 0); err != nil {
		t.Fatal(err)
	}
	if marks := forwardAnnotationsFor(t, host, user.ID, 7201); len(marks) != 0 {
		t.Fatalf("marks = %v, want no mark for a forward that was skipped", marks)
	}
}

// Another reader asking about the same message ids learns nothing: every
// lookup is scoped to the user asking.
func TestForwardMarksAreScopedToTheirReader(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-owner@example.test")
	stranger, _, _ := mailFilterFixture(t, st, "forward-stranger@example.test")
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test"})
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7301, "<mine@shop.example>", "digest-mine")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7301, time.Now().UTC())
	if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
		t.Fatal(err)
	}
	if marks := forwardAnnotationsFor(t, host, stranger.ID, 7301); len(marks) != 0 {
		t.Fatalf("marks = %v, want another reader to see nothing", marks)
	}
}

// The record of a forward outlives the audit for as long as a copy of its mail
// is left, and goes once none is.
func TestForwardRecordsGoWithTheirMail(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-purge@example.test")
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test"})
	for _, id := range []int64{7401, 7402} {
		insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, id, "<purge-"+strconv.FormatInt(id, 10)+"@shop.example>", "digest-"+strconv.FormatInt(id, 10))
		msg := storedMessage(user.ID, account.ID, inbox.ID, id, time.Now().UTC())
		if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().UTC().Add(-2 * retentionWindow).Unix()
	if _, err := db.ExecContext(ctx, `UPDATE plugin_mail_filter_forwards SET forwarded_at = ? WHERE user_id = ?`, old, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM messages WHERE user_id = ? AND id = ?`, user.ID, 7402); err != nil {
		t.Fatal(err)
	}
	if err := purgeOldEvaluations(ctx, db, user.ID); err != nil {
		t.Fatal(err)
	}
	var left []int64
	rows, err := db.QueryContext(ctx, `SELECT message_id FROM plugin_mail_filter_forwards WHERE user_id = ? ORDER BY message_id`, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		left = append(left, id)
	}
	if len(left) != 1 || left[0] != 7401 {
		t.Fatalf("records left = %v, want only the forward whose mail is still there", left)
	}
}

// Mail forwarded before the forward table existed is marked from the audit by
// the migration that creates it -- only where the rule is unedited since, so the
// address the mark names is the one the mail went to.
func TestMigrationMarksMailTheAuditSaysWasForwarded(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-migrate@example.test")
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	kept := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test"})
	edited := insertRule(t, db, user.ID, "from:shop@example.test subject:Invoice", Actions{ForwardTo: "old@example.test"})
	host.matches["from:shop@example.test subject:Invoice"] = true
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7501, "<audit@shop.example>", "digest-audit")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7501, time.Now().UTC())
	for _, rule := range []Rule{kept, edited} {
		if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
			t.Fatal(err)
		}
	}
	// Forget the records, as a database migrated from before them has none, and
	// edit the second rule after it forwarded.
	if _, err := db.ExecContext(ctx, `DELETE FROM plugin_mail_filter_forwards WHERE user_id = ?`, user.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE plugin_mail_filter_rules SET updated_at = ? WHERE id = ?`, time.Now().UTC().Add(time.Hour).Unix(), edited.ID); err != nil {
		t.Fatal(err)
	}
	// A rule whose actions are not JSON, with an audit row claiming a forward,
	// must neither fail the backfill nor be marked from it.
	var broken int64
	now := time.Now().UTC().Unix()
	if err := db.QueryRowContext(ctx, `INSERT INTO plugin_mail_filter_rules (user_id, name, query, enabled, scope_mode, actions_json, position, created_at, updated_at)
		VALUES (?, 'broken', 'from:x', 1, 'all_accounts', '', 0, ?, ?) RETURNING id`, user.ID, now-3600, now-3600).Scan(&broken); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO plugin_mail_filter_evaluations
		(user_id, rule_id, message_id, account_id, mailbox_id, phase, status, matched, evaluated_at, actions_json, created_at)
		VALUES (?, ?, 7501, ?, ?, 'inbound', 'matched', 1, ?, '{"forward":"ok"}', ?)`, user.ID, broken, account.ID, inbox.ID, now, now); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "migrations", "user", "004_forward_marks.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	backfill := text[strings.Index(text, "INSERT INTO plugin_mail_filter_forwards"):]
	if _, err := db.ExecContext(ctx, backfill); err != nil {
		t.Fatal(err)
	}
	marks := forwardAnnotationsFor(t, host, user.ID, 7501)
	if len(marks[7501]) != 1 || !strings.Contains(marks[7501][0], "books@example.test") {
		t.Fatalf("marks = %v, want only the unedited rule's forward marked", marks)
	}
}

// A rule deleted after it forwarded mail is still named on that mail, as it was
// called, and says it is gone rather than reading as a rule still in settings.
func TestForwardMarkSaysWhenItsRuleWasDeleted(t *testing.T) {
	st := openFilterStore(t)
	db := st.DB()
	ctx := context.Background()
	user, account, inbox := mailFilterFixture(t, st, "forward-deleted-rule@example.test")
	host := &fakeFilterHost{store: st, matches: map[string]bool{"from:shop@example.test": true}}
	rule := insertRule(t, db, user.ID, "from:shop@example.test", Actions{ForwardTo: "books@example.test"})
	insertMessageCopy(t, st, db, user.ID, account.ID, inbox.ID, 7601, "<gone-rule@shop.example>", "digest-gone")
	msg := storedMessage(user.ID, account.ID, inbox.ID, 7601, time.Now().UTC())
	if _, err := evaluateRule(ctx, host, db, rule, &msg, inboundPass(), 0); err != nil {
		t.Fatal(err)
	}
	if marks := forwardAnnotationsFor(t, host, user.ID, 7601); len(marks[7601]) != 1 || strings.Contains(marks[7601][0], "deleted") {
		t.Fatalf("marks = %v, want a live rule named without a deletion note", marks)
	}
	if err := deleteRule(ctx, db, user.ID, rule.ID); err != nil {
		t.Fatal(err)
	}
	got, err := (&mailFiltersBackend{}).MessageAnnotations(ctx, host, user.ID, []int64{7601})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[7601]) != 1 {
		t.Fatalf("annotations = %v, want the mark kept after its rule is deleted", got)
	}
	mark := got[7601][0]
	if !strings.Contains(mark.Summary, rule.Name) || !strings.Contains(mark.Summary, "since deleted") || mark.Metadata["rule_deleted"] != "true" {
		t.Fatalf("mark = %+v, want the old rule named and said to be deleted", mark)
	}
}
