// File overview: Mails the rule's owner when forwarding goes wrong.
//
// A rule works while nobody looks at its page, so a refused password, a
// server that stays unreachable or a message the recipient refuses would
// otherwise only be found by somebody who goes looking. Each of these is
// mailed once, through the host, to the reader's own address: never to the
// recipients and never through the rule's own outgoing server, which may be
// the very thing that is failing.

package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	"rolltop/backend/plugins"
)

const (
	// noticeInterval is how often the rules are looked over for something to
	// report.
	noticeInterval = time.Minute
	// stalledNoticeAfter is how long a rule fails before it is reported. A
	// mail host that is down for a few minutes, or answers 4xx for a while,
	// is ordinary and costs nothing; hours of it are worth knowing about.
	stalledNoticeAfter = 2 * time.Hour
	// noticeRetryDelay paces a reader whose notices cannot be sent, so a
	// broken outgoing server is not logged into every minute.
	noticeRetryDelay = 30 * time.Minute
	// maxNoticeListed bounds the messages one notice names.
	maxNoticeListed = 20

	problemCredentials = "credentials"
	problemStalled     = "stalled"
)

// noticeSender mails the reader; plugins.UserNoticeHost provides it.
type noticeSender interface {
	SendUserNotice(ctx context.Context, userID int64, notice plugins.UserNotice) error
}

// noticeLoop looks every rule over on noticeInterval. It holds no lock the
// rules' saves wait on, because a send can take as long as the outgoing
// server does.
func (m *relayManager) noticeLoop() {
	ticker := time.NewTicker(noticeInterval)
	defer ticker.Stop()
	retry := make(map[int64]time.Time)
	for {
		m.sweepAllNotices(retry, time.Now())
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *relayManager) sweepAllNotices(retry map[int64]time.Time, now time.Time) {
	users, err := m.store.ListUsers(m.ctx)
	if err != nil {
		return
	}
	for _, user := range users {
		if m.ctx.Err() != nil {
			return
		}
		if until, ok := retry[user.ID]; ok && now.Before(until) {
			continue
		}
		db, err := m.store.UserDB(m.ctx, user.ID)
		if err != nil {
			continue
		}
		if err := sweepNotices(m.ctx, db, m.notices, user.ID, now); err != nil {
			if m.ctx.Err() != nil {
				return
			}
			log.Printf("forward relay notice user_id=%d: %v", user.ID, err)
			retry[user.ID] = now.Add(noticeRetryDelay)
			continue
		}
		delete(retry, user.ID)
	}
}

// sweepNotices mails what one reader's rules have to report. A notice is
// marked as sent only after the host accepted it, so one that could not go
// out is tried again rather than lost.
func sweepNotices(ctx context.Context, db *sql.DB, notices noticeSender, userID int64, now time.Time) error {
	rules, err := listRules(ctx, db, userID, false)
	if err != nil {
		return err
	}
	for _, item := range rules {
		if err := ruleNotices(ctx, db, notices, item, now); err != nil {
			return err
		}
	}
	return nil
}

func ruleNotices(ctx context.Context, db *sql.DB, notices noticeSender, item rule, now time.Time) error {
	if !item.NotifyFailures {
		// Nothing is mailed, and what failed meanwhile is counted as told, so
		// switching notices on later does not mail old news.
		return markAllFailuresReported(ctx, db, item, now)
	}
	switch {
	case item.State == "needs_credentials" && item.NotifiedProblem != problemCredentials:
		if err := notices.SendUserNotice(ctx, item.UserID, credentialsNotice(item)); err != nil {
			return err
		}
		if err := setNotifiedProblem(recordContext(ctx), db, item, problemCredentials); err != nil {
			return err
		}
	case item.Enabled && !item.FailingSince.IsZero() && item.NotifiedProblem == "" &&
		now.Sub(item.FailingSince) >= stalledNoticeAfter:
		if err := notices.SendUserNotice(ctx, item.UserID, stalledNotice(item)); err != nil {
			return err
		}
		if err := setNotifiedProblem(recordContext(ctx), db, item, problemStalled); err != nil {
			return err
		}
	case item.Enabled && item.FailingSince.IsZero() && item.NotifiedProblem == problemStalled && item.State == "watching":
		if err := notices.SendUserNotice(ctx, item.UserID, recoveredNotice(item)); err != nil {
			return err
		}
		if err := setNotifiedProblem(recordContext(ctx), db, item, ""); err != nil {
			return err
		}
	}
	failed, ids, err := unreportedFailures(ctx, db, item, maxNoticeListed)
	if err != nil || len(ids) == 0 {
		return err
	}
	if err := notices.SendUserNotice(ctx, item.UserID, failuresNotice(item, failed, len(ids))); err != nil {
		return err
	}
	return markFailuresReported(recordContext(ctx), db, item, ids, now)
}

// recordContext outlives the sweep's own context for the write that follows a
// notice the host accepted: a shutdown between the two would otherwise leave
// the notice unrecorded and mail it again after the restart.
func recordContext(ctx context.Context) context.Context {
	return context.WithoutCancel(ctx)
}

// setNotifiedProblem records the rule-level problem just mailed. It is held
// back only by what the reader did in between -- a save, a pause, switching
// the rule back on all move updated_at and clear the problem, and recording it
// again would silence the next one. What the worker did in between is no
// reason: a rule that recovered while its outage notice was on the way still
// has to record the outage, or the notice that it works again never follows.
func setNotifiedProblem(ctx context.Context, db *sql.DB, item rule, problem string) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_rules SET notified_problem = ?
		WHERE user_id = ? AND id = ? AND notified_problem = ? AND updated_at = ?`,
		problem, item.UserID, item.ID, item.NotifiedProblem, unixOrZero(item.UpdatedAt))
	return err
}

// unreportedFailures answers the oldest failed messages not yet mailed and the
// ids of all of them. The ids are what the notice counts, and so exactly what
// is marked once it was sent: a message that fails while the notice is on its
// way is not in them, whatever its id, and is mailed next time.
func unreportedFailures(ctx context.Context, db *sql.DB, item rule, limit int) ([]ledgerEntry, []int64, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, source_uid, message_id, original_from, subject,
		size_bytes, status, attempts, error, created_at, updated_at
		FROM plugin_forward_relay_messages
		WHERE user_id = ? AND rule_id = ? AND status = ? AND notified_at = 0
		ORDER BY id`, item.UserID, item.ID, statusFailed)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var listed []ledgerEntry
	var ids []int64
	for rows.Next() {
		var entry ledgerEntry
		if err := rows.Scan(&entry.ID, &entry.SourceUID, &entry.MessageID, &entry.OriginalFrom,
			&entry.Subject, &entry.SizeBytes, &entry.Status, &entry.Attempts, &entry.Error,
			&entry.CreatedAt, &entry.UpdatedAt); err != nil {
			return nil, nil, err
		}
		ids = append(ids, entry.ID)
		if len(listed) < limit {
			listed = append(listed, entry)
		}
	}
	return listed, ids, rows.Err()
}

// markFailuresBatch bounds how many ids one statement names.
const markFailuresBatch = 500

// markFailuresReported marks the given failed messages as mailed.
func markFailuresReported(ctx context.Context, db *sql.DB, item rule, ids []int64, now time.Time) error {
	for len(ids) > 0 {
		n := min(len(ids), markFailuresBatch)
		args := []any{now.UTC().Unix(), item.UserID, item.ID}
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", n), ",")
		if _, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_messages SET notified_at = ?
			WHERE user_id = ? AND rule_id = ? AND notified_at = 0 AND id IN (`+placeholders+`)`, args...); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// markAllFailuresReported marks every failed message of a rule as mailed, as
// long as the rule still has notices switched off: the sweep read the rule a
// moment ago, and a reader who switched them on since must not lose the
// failures that come after.
func markAllFailuresReported(ctx context.Context, db *sql.DB, item rule, now time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_forward_relay_messages SET notified_at = ?
		WHERE user_id = ? AND rule_id = ? AND status = ? AND notified_at = 0
		AND EXISTS (SELECT 1 FROM plugin_forward_relay_rules r
			WHERE r.user_id = plugin_forward_relay_messages.user_id
			AND r.id = plugin_forward_relay_messages.rule_id AND r.notify_failures = 0)`,
		now.UTC().Unix(), item.UserID, item.ID, statusFailed)
	return err
}

const noticeWhere = "Settings > Account > Plugins > Forward with sender"

func ruleSource(item rule) string {
	return fmt.Sprintf("%s on %s, folder %s", item.Username, item.IMAPHost, item.Mailbox)
}

func credentialsNotice(item rule) plugins.UserNotice {
	var b strings.Builder
	fmt.Fprintf(&b, "Rolltop has stopped forwarding mail for the rule %q (%s) because a mail server refused its login.\n\n", item.Name, ruleSource(item))
	if reason := oneLine(item.LastError); reason != "" {
		fmt.Fprintf(&b, "The last attempt ended with:\n\n    %s\n\n", reason)
	}
	b.WriteString("The rule is switched off until the password is entered again. Nothing is lost: mail that arrives in the meantime stays in the folder and is forwarded once the rule runs again.\n\n")
	fmt.Fprintf(&b, "Enter the password under %s.\n", noticeWhere)
	return plugins.UserNotice{
		Subject:  fmt.Sprintf("Forwarding %q stopped: the login was refused", item.Name),
		BodyText: b.String(),
	}
}

func stalledNotice(item rule) plugins.UserNotice {
	var b strings.Builder
	fmt.Fprintf(&b, "Rolltop has not been able to forward mail for the rule %q (%s) since %s.\n\n",
		item.Name, ruleSource(item), item.FailingSince.UTC().Format("2 Jan 2006 15:04 UTC"))
	if strings.TrimSpace(item.LastError) != "" {
		fmt.Fprintf(&b, "The last error was:\n\n    %s\n\n", oneLine(item.LastError))
	}
	b.WriteString("It keeps trying. Nothing is lost: what arrives in the meantime is forwarded once it works again, and you will get a message when it does.\n\n")
	fmt.Fprintf(&b, "The rule's status is under %s.\n", noticeWhere)
	return plugins.UserNotice{
		Subject:  fmt.Sprintf("Forwarding %q has not worked for %s", item.Name, describeDuration(stalledNoticeAfter)),
		BodyText: b.String(),
	}
}

func recoveredNotice(item rule) plugins.UserNotice {
	var b strings.Builder
	fmt.Fprintf(&b, "The rule %q (%s) is forwarding mail again. What arrived while it was failing is being forwarded now.\n\n", item.Name, ruleSource(item))
	fmt.Fprintf(&b, "What it sent is listed under %s.\n", noticeWhere)
	return plugins.UserNotice{
		Subject:  fmt.Sprintf("Forwarding %q works again", item.Name),
		BodyText: b.String(),
	}
}

func failuresNotice(item rule, failed []ledgerEntry, total int) plugins.UserNotice {
	var b strings.Builder
	noun, pronoun := "messages", "them"
	if total == 1 {
		noun, pronoun = "message", "it"
	}
	fmt.Fprintf(&b, "Rolltop could not forward %d %s for the rule %q (%s) to %s and has given up on %s:\n\n",
		total, noun, item.Name, ruleSource(item), item.ForwardTo, pronoun)
	for _, entry := range failed {
		subject := oneLine(entry.Subject)
		if subject == "" {
			subject = "(no subject)"
		}
		fmt.Fprintf(&b, "- %s", subject)
		if from := oneLine(entry.OriginalFrom); from != "" {
			fmt.Fprintf(&b, ", from %s", from)
		}
		b.WriteString("\n")
		if reason := oneLine(entry.Error); reason != "" {
			fmt.Fprintf(&b, "  %s\n", reason)
		}
	}
	if rest := total - len(failed); rest > 0 {
		fmt.Fprintf(&b, "- and %d more\n", rest)
	}
	b.WriteString("\nThe messages are still in the folder; forward them by hand if they are needed. The rule goes on with the mail behind them.\n\n")
	fmt.Fprintf(&b, "Every message's outcome is listed under %s.\n", noticeWhere)
	return plugins.UserNotice{
		Subject:  fmt.Sprintf("Forwarding %q: %d %s could not be forwarded", item.Name, total, noun),
		BodyText: b.String(),
	}
}

func oneLine(value string) string {
	return truncate(strings.Join(strings.Fields(value), " "), 300)
}

func describeDuration(d time.Duration) string {
	if d%time.Hour == 0 {
		hours := int(d / time.Hour)
		if hours == 1 {
			return "an hour"
		}
		return fmt.Sprintf("%d hours", hours)
	}
	return d.String()
}
