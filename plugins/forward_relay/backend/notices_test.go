package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"rolltop/backend/plugins"
)

type sentNotice struct {
	userID int64
	notice plugins.UserNotice
}

type fakeNotices struct {
	mu     sync.Mutex
	sent   []sentNotice
	err    error
	onSend func()
}

func (n *fakeNotices) SendUserNotice(_ context.Context, userID int64, notice plugins.UserNotice) error {
	if n.onSend != nil {
		n.onSend()
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.err != nil {
		return n.err
	}
	n.sent = append(n.sent, sentNotice{userID: userID, notice: notice})
	return nil
}

func (n *fakeNotices) take() []sentNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.sent
	n.sent = nil
	return out
}

func (f *fixture) sweep(t *testing.T, notices *fakeNotices, userID int64, now time.Time) error {
	t.Helper()
	return sweepNotices(context.Background(), f.db(t), notices, userID, now)
}

func (f *fixture) failOneMessage(t *testing.T, item rule, n int) {
	t.Helper()
	f.mailbox.deliver(invoice(n), time.Now())
	f.sender.errs = []error{refusal("SMTP RCPT TO", 550, "5.1.1 sender not registered")}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
}

func TestFailedMessageIsMailedOnce(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{}
	item := f.createRule(t)
	f.failOneMessage(t, item, 1)
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	sent := notices.take()
	if len(sent) != 1 || sent[0].userID != f.owner.ID {
		t.Fatalf("notices = %+v, want one to the rule's owner", sent)
	}
	body := sent[0].notice.BodyText
	if !strings.Contains(sent[0].notice.Subject, "1 message could not be forwarded") ||
		!strings.Contains(body, "Rechnung 1") || !strings.Contains(body, "sender not registered") {
		t.Fatalf("notice does not name the message and the refusal: %+v", sent[0].notice)
	}
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if again := notices.take(); len(again) != 0 {
		t.Fatalf("the same failure was mailed again: %+v", again)
	}
	// A later failure is news of its own.
	f.failOneMessage(t, item, 2)
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 || strings.Contains(sent[0].notice.BodyText, "Rechnung 1") {
		t.Fatalf("second notice = %+v, want one naming only the new failure", sent)
	}
}

func TestNoticeThatCouldNotBeSentIsTriedAgain(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{err: errors.New("no sending identity is configured")}
	item := f.createRule(t)
	f.failOneMessage(t, item, 1)
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err == nil {
		t.Fatal("a notice the host refused was reported as sent")
	}
	notices.err = nil
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 {
		t.Fatalf("notices = %d, want the failure mailed once the host could send", len(sent))
	}
}

func TestRefusedLoginIsMailedOncePerSuspension(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{}
	item := f.createRule(t)
	suspend := func() {
		f.mailbox.loginErr = errors.New("login to IMAP server w0123:993: Authentication failed.")
		worker := newRelayWorker(context.Background(), f.st, f.mailbox, f.sender, item)
		_, _ = worker.runOnce()
		f.mailbox.loginErr = nil
	}
	suspend()
	for i := 0; i < 2; i++ {
		if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	sent := notices.take()
	if len(sent) != 1 || !strings.Contains(sent[0].notice.Subject, "login was refused") ||
		!strings.Contains(sent[0].notice.BodyText, "Check the username and password") {
		t.Fatalf("notices = %+v, want one about the refused login", sent)
	}
	// Switched on again and refused again: that is a second refusal to report.
	if err := setRuleEnabled(context.Background(), f.db(t), item.UserID, item.ID, true); err != nil {
		t.Fatal(err)
	}
	suspend()
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 {
		t.Fatalf("notices after the second refusal = %d, want 1", len(sent))
	}
}

func TestLongOutageIsMailedAndSoIsTheRecovery(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{}
	item := f.createRule(t)
	ctx := context.Background()
	began := time.Now().Add(-3 * time.Hour)
	if err := setRuleState(ctx, f.db(t), item, "retrying", "connect to SMTP server: timeout", time.Time{}, time.Time{}, began); err != nil {
		t.Fatal(err)
	}
	// A later failure keeps the start of the run.
	if err := setRuleState(ctx, f.db(t), item, "retrying", "connect to SMTP server: timeout", time.Time{}, time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// An hour in, nothing is said yet.
	if err := f.sweep(t, notices, f.owner.ID, began.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 0 {
		t.Fatalf("a short outage was mailed: %+v", sent)
	}
	for i := 0; i < 2; i++ {
		if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	sent := notices.take()
	if len(sent) != 1 || !strings.Contains(sent[0].notice.Subject, "has not worked for 2 hours") {
		t.Fatalf("notices = %+v, want one about the outage", sent)
	}
	if err := setRuleState(ctx, f.db(t), item, "watching", "", time.Now(), time.Time{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if sent := notices.take(); len(sent) != 1 || !strings.Contains(sent[0].notice.Subject, "works again") {
		t.Fatalf("notices = %+v, want one saying it works again", sent)
	}
}

func TestNoticesSwitchedOffMailNothingLater(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{}
	form := ruleForm()
	form["notify_failures"] = false
	code, out := f.call(t, f.owner.ID, http.MethodPost, "plugins/forward_relay/rules", form)
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, out)
	}
	if out["rule"].(map[string]any)["notify_failures"] != false {
		t.Fatalf("rule view = %v, want notices off", out["rule"])
	}
	item, err := getRule(context.Background(), f.db(t), f.owner.ID, int64(out["rule"].(map[string]any)["id"].(float64)))
	if err != nil {
		t.Fatal(err)
	}
	f.failOneMessage(t, item, 1)
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 0 {
		t.Fatalf("a rule with notices off mailed %+v", sent)
	}
	// Switching notices on does not mail what failed while they were off.
	item, _ = getRule(context.Background(), f.db(t), item.UserID, item.ID)
	on := item
	on.NotifyFailures = true
	if _, err := updateRule(context.Background(), f.db(t), item, on, false); err != nil {
		t.Fatal(err)
	}
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 0 {
		t.Fatalf("old failures were mailed once notices were switched on: %+v", sent)
	}
}

func TestNoticesDefaultOnAndAnEditKeepsTheChoice(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	if !item.NotifyFailures {
		t.Fatal("a new rule does not mail failures")
	}
	form := ruleForm()
	delete(form["imap"].(map[string]any), "password")
	form["notify_failures"] = false
	path := fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID)
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusOK {
		t.Fatalf("edit: %d %v", code, out)
	}
	delete(form, "notify_failures")
	form["name"] = "renamed"
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusOK {
		t.Fatalf("edit: %d %v", code, out)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.NotifyFailures {
		t.Fatal("an edit that did not mention notices switched them back on")
	}
}

func TestNoticesNeverReachAnotherReader(t *testing.T) {
	f := newFixture(t)
	notices := &fakeNotices{}
	item := f.createRule(t)
	f.failOneMessage(t, item, 1)
	if err := f.sweep(t, notices, f.other.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 0 {
		t.Fatalf("another reader's sweep mailed the owner's failure: %+v", sent)
	}
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 || sent[0].userID != f.owner.ID {
		t.Fatalf("owner's sweep = %+v", sent)
	}
}

// A rule that recovers while its outage notice is being sent still records
// the outage, so the next sweep says it works again.
func TestRecoveryDuringTheOutageNoticeIsStillAnnounced(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	ctx := context.Background()
	if err := setRuleState(ctx, f.db(t), item, "retrying", "connect to SMTP server: timeout", time.Time{}, time.Time{}, time.Now().Add(-3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	notices := &fakeNotices{}
	notices.onSend = func() {
		notices.onSend = nil
		if err := setRuleState(ctx, f.db(t), item, "watching", "", time.Now(), time.Time{}, time.Now()); err != nil {
			t.Error(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	sent := notices.take()
	if len(sent) != 2 || !strings.Contains(sent[0].notice.Subject, "has not worked") || !strings.Contains(sent[1].notice.Subject, "works again") {
		subjects := make([]string, 0, len(sent))
		for _, notice := range sent {
			subjects = append(subjects, notice.notice.Subject)
		}
		t.Fatalf("notices = %q, want the outage and then its end", subjects)
	}
}

// A message that fails while a notice is on its way is not in that notice, so
// it must not be counted as told -- even when its ledger row is older than the
// ones the notice named, as a message that was retrying for a while is.
func TestFailureDuringANoticeIsMailedNextTime(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.failOneMessage(t, item, 1)
	db := f.db(t)
	ctx := context.Background()
	var newest int64
	if err := db.QueryRowContext(ctx, `SELECT MAX(id) FROM plugin_forward_relay_messages WHERE user_id = ? AND rule_id = ?`,
		f.owner.ID, item.ID).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	// An older row, still retrying, turns failed mid-send.
	var older int64
	if err := db.QueryRowContext(ctx, `INSERT INTO plugin_forward_relay_messages
		(id, user_id, rule_id, source_uidvalidity, source_uid, message_id, original_from, subject, size_bytes,
		 status, attempts, error, created_at, updated_at)
		SELECT id - 1000, user_id, rule_id, source_uidvalidity, source_uid + 1000, message_id, original_from,
		 'Rechnung retried', size_bytes, 'retrying', attempts, error, created_at, updated_at
		FROM plugin_forward_relay_messages WHERE id = ? RETURNING id`, newest).Scan(&older); err != nil {
		t.Fatal(err)
	}
	notices := &fakeNotices{onSend: func() {
		if _, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_messages SET status = ? WHERE id = ?`,
			statusFailed, older); err != nil {
			t.Error(err)
		}
	}}
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 || strings.Contains(sent[0].notice.BodyText, "Rechnung retried") {
		t.Fatalf("first notice = %+v, want one naming only the failure it saw", sent)
	}
	notices.onSend = nil
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 || !strings.Contains(sent[0].notice.BodyText, "Rechnung retried") {
		t.Fatalf("second notice = %+v, want the failure that arrived mid-send", sent)
	}
}

// A sweep that read the rule with notices off must not count as told a failure
// the reader switched notices on for in the meantime.
func TestSwitchingNoticesOnMidSweepKeepsTheFailure(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	db := f.db(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET notify_failures = 0 WHERE user_id = ? AND id = ?`,
		f.owner.ID, item.ID); err != nil {
		t.Fatal(err)
	}
	rules, err := listRules(ctx, db, f.owner.ID, false)
	if err != nil || len(rules) != 1 || rules[0].NotifyFailures {
		t.Fatalf("rules = %+v, err = %v; want the rule with notices off", rules, err)
	}
	stale := rules[0]
	if _, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET notify_failures = 1 WHERE user_id = ? AND id = ?`,
		f.owner.ID, item.ID); err != nil {
		t.Fatal(err)
	}
	f.failOneMessage(t, item, 1)
	notices := &fakeNotices{}
	if err := ruleNotices(ctx, db, notices, stale, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := f.sweep(t, notices, f.owner.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if sent := notices.take(); len(sent) != 1 || !strings.Contains(sent[0].notice.BodyText, "Rechnung 1") {
		t.Fatalf("notices = %+v, want the failure mailed once notices were on", sent)
	}
}
