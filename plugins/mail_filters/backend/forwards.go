// File overview: The durable record of what a filter forwarded, and the mark it puts on that mail.

package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"rolltop/backend/plugins"
)

const (
	// forwardAnnotationKind is the kind the frontend reads to draw the mark.
	forwardAnnotationKind = "filter-forward"
	// maxForwardMarksPerMessage bounds what one message carries. Two rules
	// forwarding the same mail to two people is ordinary; a dozen is not
	// something a list row can say anyway.
	maxForwardMarksPerMessage = 3
	forwardMarkBatchSize      = 200
)

// recordForward remembers that a rule forwarded a message, once the forward has
// gone out. The message is remembered by its row and by what a move leaves
// unchanged -- its account, its Message-ID and the digest of its bytes --
// because a rule that forwards and then archives replaces the row in the same
// pass: a move creates the message in its destination anew. The digest is
// what keeps the Message-ID honest. A sender chooses that header, so a header
// alone would let any later mail carrying the same one wear the mark.
func recordForward(ctx context.Context, db *sql.DB, rule Rule, msg plugins.StoredMessageContext, now time.Time) error {
	_, err := db.ExecContext(ctx, `INSERT INTO plugin_mail_filter_forwards
		(user_id, rule_id, rule_name, account_id, message_id, message_id_header, content_sha, forwarded_to, forwarded_at)
		SELECT m.user_id, CAST(? AS BIGINT), CAST(? AS TEXT), m.account_id, m.id, m.message_id_header, COALESCE(b.sha256, ''),
			CAST(? AS TEXT), CAST(? AS BIGINT)
		FROM messages m
		LEFT JOIN blobs b ON b.id = m.blob_id AND b.user_id = m.user_id
		WHERE m.user_id = ? AND m.id = ?`,
		rule.ID, strings.TrimSpace(rule.Name), strings.TrimSpace(rule.Actions.ForwardTo), now.UTC().Unix(), msg.UserID, msg.MessageID)
	return err
}

// MessageAnnotations marks the mail a filter forwarded. Only rows of this
// plugin's own table answer, never a header on the message: the
// X-Rolltop-Forwarded-By marker sits on the copy that left, not on the mail
// that stayed, and anything a sender can write is no proof a rule acted.
func (*mailFiltersBackend) MessageAnnotations(ctx context.Context, host plugins.BackendHost, userID int64, messageIDs []int64) (map[int64][]plugins.MessageAnnotation, error) {
	out := map[int64][]plugins.MessageAnnotation{}
	if userID <= 0 || len(messageIDs) == 0 {
		return out, nil
	}
	db, err := userDB(ctx, host, userID)
	if err != nil {
		return nil, err
	}
	marks, err := forwardMarks(ctx, db, userID, messageIDs)
	if err != nil {
		return nil, err
	}
	for messageID, list := range marks {
		for _, mark := range list {
			out[messageID] = append(out[messageID], mark.annotation())
		}
	}
	return out, nil
}

type forwardMark struct {
	ID          int64
	RuleName    string
	RuleDeleted bool
	ForwardedTo string
	ForwardedAt int64
}

func (m forwardMark) annotation() plugins.MessageAnnotation {
	// The rule is named as it was when it forwarded the mail: a reader looking
	// at mail forwarded months ago recognises the name they gave it, and a rule
	// deleted since says so rather than reading as one still in their settings.
	by := "by a filter"
	if m.RuleName != "" {
		by = fmt.Sprintf("by the filter \u201c%s\u201d", m.RuleName)
	}
	if m.RuleDeleted {
		by += ", since deleted"
	}
	metadata := map[string]string{
		"forwarded_to": m.ForwardedTo,
		"rule_name":    m.RuleName,
	}
	if m.RuleDeleted {
		metadata["rule_deleted"] = "true"
	}
	if m.ForwardedAt > 0 {
		metadata["forwarded_at"] = time.Unix(m.ForwardedAt, 0).UTC().Format(time.RFC3339)
	}
	return plugins.MessageAnnotation{
		PluginID: pluginID,
		Kind:     forwardAnnotationKind,
		Label:    "Forwarded",
		Level:    "info",
		Summary:  fmt.Sprintf("Forwarded to %s %s.", m.ForwardedTo, by),
		Metadata: metadata,
	}
}

// forwardMarks answers, for each message, the forwards that name it: by its
// own row, or -- for the row a move created -- by the same account, the same
// Message-ID and the same bytes. Where either side's digest is unknown the
// Message-ID within the account decides, which is the most a pruned or
// never-stored blob leaves to go on. Each rule and address is said once, the
// latest forward first.
func forwardMarks(ctx context.Context, db *sql.DB, userID int64, messageIDs []int64) (map[int64][]forwardMark, error) {
	out := map[int64][]forwardMark{}
	ids := uniqueIDs(messageIDs)
	for start := 0; start < len(ids); start += forwardMarkBatchSize {
		end := min(start+forwardMarkBatchSize, len(ids))
		chunk := ids[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, 2*len(chunk)+4)
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := db.QueryContext(ctx, `SELECT hit.message_id, f.id, COALESCE(r.name, f.rule_name), r.id IS NULL, f.forwarded_to, f.forwarded_at
			FROM (
				SELECT m.id AS message_id, f.id AS forward_id
				FROM messages m
				JOIN plugin_mail_filter_forwards f ON f.user_id = m.user_id AND f.message_id = m.id AND f.account_id = m.account_id
				WHERE m.user_id = ? AND m.id IN (`+placeholders+`)
				UNION
				SELECT m.id, f.id
				FROM messages m
				LEFT JOIN blobs b ON b.id = m.blob_id AND b.user_id = m.user_id
				JOIN plugin_mail_filter_forwards f ON f.user_id = m.user_id AND f.account_id = m.account_id
					AND f.message_id_header <> '' AND f.message_id_header = m.message_id_header
					AND (f.content_sha = '' OR COALESCE(b.sha256, '') = '' OR f.content_sha = b.sha256)
				WHERE m.user_id = ? AND m.message_id_header <> '' AND m.id IN (`+placeholders+`)
			) hit
			JOIN plugin_mail_filter_forwards f ON f.id = hit.forward_id
			LEFT JOIN plugin_mail_filter_rules r ON r.id = f.rule_id AND r.user_id = f.user_id
			ORDER BY hit.message_id, f.forwarded_at DESC, f.id DESC`, args...)
		if err != nil {
			return nil, err
		}
		seen := map[int64]map[string]bool{}
		for rows.Next() {
			var messageID int64
			var mark forwardMark
			if err := rows.Scan(&messageID, &mark.ID, &mark.RuleName, &mark.RuleDeleted, &mark.ForwardedTo, &mark.ForwardedAt); err != nil {
				_ = rows.Close()
				return nil, err
			}
			mark.RuleName = strings.TrimSpace(mark.RuleName)
			mark.ForwardedTo = strings.TrimSpace(mark.ForwardedTo)
			if mark.ForwardedTo == "" || len(out[messageID]) >= maxForwardMarksPerMessage {
				continue
			}
			key := strings.ToLower(mark.RuleName + "\x00" + mark.ForwardedTo)
			if seen[messageID] == nil {
				seen[messageID] = map[string]bool{}
			}
			if seen[messageID][key] {
				continue
			}
			seen[messageID][key] = true
			out[messageID] = append(out[messageID], mark)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// purgeForwardsOfGoneMail drops the record of a forward once no copy of the
// message it names is left to carry the mark. A record younger than the
// retention window stays regardless, because the row a move creates arrives
// with the next sync of its destination, not with the move.
func purgeForwardsOfGoneMail(ctx context.Context, db *sql.DB, userID int64, cutoff int64) error {
	_, err := db.ExecContext(ctx, `DELETE FROM plugin_mail_filter_forwards f
		WHERE f.user_id = ? AND f.forwarded_at < ?
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.user_id = f.user_id AND m.id = f.message_id)
		AND NOT (f.message_id_header <> '' AND EXISTS (SELECT 1 FROM messages m
			WHERE m.user_id = f.user_id AND m.message_id_header = f.message_id_header AND m.account_id = f.account_id))`,
		userID, cutoff)
	return err
}
