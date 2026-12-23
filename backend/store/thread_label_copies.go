// File overview: Collapsing the rows that repeat one mail when a thread is
// drawn. Two things put a second row beside a message the thread already shows:
//
//   - Gmail's All Mail is a view over messages that already live in a real
//     folder, so an account mirroring it holds two rows per delivery.
//   - A mail one of the reader's accounts sent to another, or to itself, is in
//     the sender's Sent folder and in the Inbox it arrived in.
//
// Both came out as the same mail, twice, one above the other.
//
// This is a rendering decision and nothing else. The thread queries keep
// returning every row, because read state, star state, mailbox filters and
// conversation-level moves all have to reach every physical copy; only the view
// that draws the thread collapses, and it is handed the ids it hid so the
// actions taken on a drawn message still reach the rows behind it.
//
// Cross-account detection in message_duplicates.go is not pre-empted either:
// copies two accounts received are two deliveries and are left to it, and two
// real folders of one account are two places the reader filed the message and
// keep both rows. The copy the sender kept is neither: nobody delivered it and
// nobody filed it, and detection never judges it because Sent is not a folder it
// may hide mail in.

package store

import (
	"context"
	"database/sql"
	"sort"
	"strings"
)

// threadCopyLookupBatch caps one IN list of mailbox ids, keeping the statement
// inside the driver's parameter limit for a thread that spans many folders.
const threadCopyLookupBatch = 500

// ThreadCopyCollapse is what a thread renders and what it hid to get there.
type ThreadCopyCollapse struct {
	// Messages is the thread to draw. A row that stood in for others carries
	// their read and star state merged in, so the drawn thread agrees with the
	// conversation row the list printed from the same copies.
	Messages []MessageRecord
	// CopyIDs maps a drawn row to every physical row it stands for, itself
	// included, and holds an entry only where that is more than one. Marking a
	// drawn message read or unread has to reach all of them: the rows are one
	// mail, and leaving one behind leaves the conversation unread in
	// the list after the reader has read it.
	CopyIDs map[int64][]int64
	// StandIn maps a hidden row to the row drawn in its place. The message view
	// opens a row by id and reads it back out of the thread it rendered, so a
	// caller whose row was hidden follows this to the one that replaced it.
	StandIn map[int64]int64
}

// threadCopyPlace is what a row's folder says about it.
type threadCopyPlace struct {
	// LabelView marks a view over mail stored elsewhere.
	LabelView bool
	Role      string
}

// threadCopyGroups indexes the rows sharing a Message-ID and keeps only the
// groups holding more than one. A row without a Message-ID is left out entirely:
// there is no evidence it is a second copy of anything, and grouping those
// together would merge unrelated mail.
func threadCopyGroups(messages []MessageRecord) map[string][]int {
	groups := map[string][]int{}
	for i, msg := range messages {
		header := strings.TrimSpace(msg.MessageIDHeader)
		if header == "" {
			continue
		}
		groups[header] = append(groups[header], i)
	}
	for header, group := range groups {
		if len(group) < 2 {
			delete(groups, header)
		}
	}
	return groups
}

// threadCopyMailboxIDs lists the distinct folders the grouped rows sit in, so
// the folder lookup asks only about rows a decision is actually made from.
func threadCopyMailboxIDs(messages []MessageRecord, groups map[string][]int) []int64 {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(groups))
	for _, group := range groups {
		for _, i := range group {
			id := messages[i].MailboxID
			if id == 0 || seen[id] {
				continue
			}
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// threadCopyPlaces reads the role of the given folders and which of them are
// views over mail stored elsewhere. It reads name and role because that is what
// isLabelViewMailbox decides from once the SPECIAL-USE attributes the folder was
// discovered with are no longer at hand.
//
// That covers the folder this exists for: Gmail advertises \All on All Mail in
// every language and the syncer stores it as a role. \Flagged and \Important
// have no role to be stored as, so Starred and Important are recognized only
// under their English names - a localized account mirroring one of those still
// sees it repeated. Storing the attributes would close that, and is a schema
// change rather than a read-time one.
func (s *Store) threadCopyPlaces(ctx context.Context, db *sql.DB, userID int64, mailboxIDs []int64) (map[int64]threadCopyPlace, error) {
	out := map[int64]threadCopyPlace{}
	for start := 0; start < len(mailboxIDs); start += threadCopyLookupBatch {
		end := min(start+threadCopyLookupBatch, len(mailboxIDs))
		chunk := mailboxIDs[start:end]
		args := make([]any, 0, len(chunk)+1)
		args = append(args, userID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := db.QueryContext(ctx, `SELECT id, name, role FROM mailboxes
			WHERE user_id = ? AND id IN (`+sqlPlaceholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var name, role string
			if err := rows.Scan(&id, &name, &role); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = threadCopyPlace{
				LabelView: isLabelViewMailbox(name, role, nil),
				Role:      normalizeMailboxRole(role),
			}
		}
		err = rows.Err()
		closeErr := rows.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return out, nil
}

// CollapseThreadCopies decides what a thread draws for the rows it was given.
// openedID is the row the reader opened, zero when there is none. A thread
// holding no Message-ID twice - which is nearly every thread - is returned as it
// came, without a query.
func (s *Store) CollapseThreadCopies(ctx context.Context, userID, openedID int64, messages []MessageRecord) (ThreadCopyCollapse, error) {
	collapse := ThreadCopyCollapse{Messages: messages}
	groups := threadCopyGroups(messages)
	mailboxIDs := threadCopyMailboxIDs(messages, groups)
	if len(mailboxIDs) == 0 {
		return collapse, nil
	}
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return collapse, err
	}
	places, err := s.threadCopyPlaces(ctx, db, userID, mailboxIDs)
	if err != nil {
		return collapse, err
	}
	addresses, err := s.accountAddressesForUser(ctx, userID)
	if err != nil {
		return collapse, err
	}
	return collapseThreadCopies(messages, groups, places, addresses, openedID), nil
}

// drawnThreadCopy is one drawn row and the rows hidden behind it.
type drawnThreadCopy struct {
	drawn  int
	hidden []int
}

// drawnLabelViewCopies names, for the rows one account holds of one message, the
// rows it draws. The rule is the narrow one: a copy is hidden only because it
// sits in a view over a copy the thread already draws.
//
// Real folders always survive - two of them are two places the reader filed the
// message, and the thread has no business deciding one of them away. A group
// that is nothing but views still draws one of them, because such a message
// lives nowhere else: archived Gmail mail carries no label at all, and hiding
// the last copy of a message is never right. Which one it draws is the first,
// and the rows arrive ordered by date and id, so the choice does not move
// between two renders of the same thread.
func drawnLabelViewCopies(messages []MessageRecord, group []int, places map[int64]threadCopyPlace) []drawnThreadCopy {
	var drawn []drawnThreadCopy
	var views []int
	for _, i := range group {
		if places[messages[i].MailboxID].LabelView {
			views = append(views, i)
			continue
		}
		drawn = append(drawn, drawnThreadCopy{drawn: i})
	}
	if len(views) == 0 {
		return drawn
	}
	if len(drawn) == 0 {
		return []drawnThreadCopy{{drawn: views[0], hidden: views[1:]}}
	}
	drawn[0].hidden = views
	return drawn
}

// isSenderCopy reports whether a row is the copy its account kept of mail it
// sent. The Sent folder says so outright. A label view cannot - All Mail holds
// what arrived beside what was sent - so there the sender's address has to be
// one of that account's own.
func isSenderCopy(msg MessageRecord, place threadCopyPlace, addresses map[int64]map[string]bool) bool {
	if place.Role == "sent" {
		return true
	}
	return place.LabelView && addresses[msg.AccountID][SenderIdentity(msg.FromAddr)]
}

// foldSenderCopies folds the copy the sender kept into the delivery of the same
// mail, which is what a reader writing from one of their accounts to another has
// in front of them: one mail, held by both ends.
//
// Exactly one delivery takes part. Several are several deliveries, or several
// folders the reader filed the message in, and those stay drawn. A Message-ID is
// the sender's to choose, so a delivery that names a different sender is not
// taken for the reader's own mail and stands beside it.
//
// The row the reader opened is the one drawn, whichever end it is: Delete and
// Archive act on the folder of the drawn row, and pressing Delete on a mail
// opened from Sent must not take it out of another account's Inbox instead.
// Otherwise it is the delivery, unless that one was thrown away or reported as
// spam and the Sent copy is the one still in its place.
func foldSenderCopies(messages []MessageRecord, rows []drawnThreadCopy, places map[int64]threadCopyPlace, addresses map[int64]map[string]bool, openedID int64) []drawnThreadCopy {
	place := func(row int) threadCopyPlace { return places[messages[rows[row].drawn].MailboxID] }
	opened := -1
	for row := range rows {
		for _, i := range append([]int{rows[row].drawn}, rows[row].hidden...) {
			if openedID != 0 && messages[i].ID == openedID {
				opened = row
			}
		}
	}
	setAside := func(row int) bool { return place(row).Role == "trash" || place(row).Role == "junk" }

	sender := ""
	sent := map[int]bool{}
	firstSent := -1
	for row := range rows {
		msg := messages[rows[row].drawn]
		identity := SenderIdentity(msg.FromAddr)
		if identity == "" || (sender != "" && identity != sender) || !isSenderCopy(msg, place(row), addresses) {
			continue
		}
		sender = identity
		sent[row] = true
		if firstSent < 0 {
			firstSent = row
		}
	}
	if firstSent < 0 {
		return rows
	}
	delivery := -1
	for row := range rows {
		if sent[row] || place(row).Role == "drafts" || SenderIdentity(messages[rows[row].drawn].FromAddr) != sender {
			continue
		}
		if row == opened {
			delivery = row
			break
		}
		if delivery < 0 || (setAside(delivery) && !setAside(row)) {
			delivery = row
		}
	}
	if delivery < 0 {
		return rows
	}
	drawn := delivery
	if sent[opened] {
		drawn = opened
	} else if delivery != opened && setAside(delivery) {
		drawn = firstSent
	}

	folded := drawnThreadCopy{drawn: rows[drawn].drawn, hidden: append([]int(nil), rows[drawn].hidden...)}
	out := make([]drawnThreadCopy, 0, len(rows))
	for row := range rows {
		if row == drawn {
			continue
		}
		if sent[row] || row == delivery {
			folded.hidden = append(folded.hidden, rows[row].drawn)
			folded.hidden = append(folded.hidden, rows[row].hidden...)
			continue
		}
		out = append(out, rows[row])
	}
	return append(out, folded)
}

// collapseThreadCopies applies both rules to every group and rebuilds the thread
// around what is left. Label views go first and per account, so what the second
// rule compares is one row per place an account really holds the mail in.
func collapseThreadCopies(messages []MessageRecord, groups map[string][]int, places map[int64]threadCopyPlace, addresses map[int64]map[string]bool, openedID int64) ThreadCopyCollapse {
	collapse := ThreadCopyCollapse{Messages: messages}
	drop := map[int]bool{}
	copies := map[int64][]int64{}
	standIn := map[int64]int64{}
	merged := map[int]MessageRecord{}
	for _, group := range groups {
		var accounts []int64
		byAccount := map[int64][]int{}
		for _, i := range group {
			account := messages[i].AccountID
			if _, ok := byAccount[account]; !ok {
				accounts = append(accounts, account)
			}
			byAccount[account] = append(byAccount[account], i)
		}
		var rows []drawnThreadCopy
		for _, account := range accounts {
			rows = append(rows, drawnLabelViewCopies(messages, byAccount[account], places)...)
		}
		// Thread order rather than account order, so "the first" of several
		// rows is the same row whichever account happened to come first.
		sort.Slice(rows, func(a, b int) bool { return rows[a].drawn < rows[b].drawn })
		for _, row := range foldSenderCopies(messages, rows, places, addresses, openedID) {
			if len(row.hidden) == 0 {
				continue
			}
			keep := messages[row.drawn]
			ids := []int64{keep.ID}
			for _, i := range row.hidden {
				drop[i] = true
				standIn[messages[i].ID] = keep.ID
				ids = append(ids, messages[i].ID)
				// The list ANDs read state and ORs stars across the same copies
				// (dedupeConversationMessages), so a thread that merged them any
				// other way would disagree with the row the reader clicked.
				keep.IsRead = keep.IsRead && messages[i].IsRead
				keep.IsStarred = keep.IsStarred || messages[i].IsStarred
				keep.HasAttachments = keep.HasAttachments || messages[i].HasAttachments
			}
			merged[row.drawn] = keep
			copies[keep.ID] = ids
		}
	}
	if len(drop) == 0 {
		return collapse
	}
	out := make([]MessageRecord, 0, len(messages)-len(drop))
	for i, msg := range messages {
		if drop[i] {
			continue
		}
		if replacement, ok := merged[i]; ok {
			msg = replacement
		}
		out = append(out, msg)
	}
	collapse.Messages = out
	collapse.CopyIDs = copies
	collapse.StandIn = standIn
	return collapse
}

// ThreadCopyIDsForMessage lists the other rows that are the same mail as this
// one: what a thread folds together with it, and every row a label view of its
// account holds. A flag the reader sets on a drawn message has to reach them. A
// star cleared on one row and left on another is a star the list keeps showing,
// because it ORs the flag across the copies, and the reader cannot remove it
// from a row nothing draws.
func (s *Store) ThreadCopyIDsForMessage(ctx context.Context, userID, messageID int64) ([]int64, error) {
	db, err := s.dataDB(ctx, userID)
	if err != nil {
		return nil, err
	}
	// A copy another account holds takes part only while the thread draws it:
	// one detection has hidden is not in the thread this decision mirrors.
	rows, err := db.QueryContext(ctx, `SELECT other.id, other.account_id, other.mailbox_id, other.message_id_header, other.from_addr
		FROM messages self
		JOIN messages other ON other.user_id = self.user_id
			AND other.message_id_header = self.message_id_header
			AND (other.account_id = self.account_id OR other.duplicate_of_message_id = 0)
		WHERE self.user_id = ? AND self.id = ? AND self.message_id_header <> ''
		ORDER BY other.date_unix, other.id`, userID, messageID)
	if err != nil {
		return nil, err
	}
	var candidates []MessageRecord
	for rows.Next() {
		var item MessageRecord
		if err := rows.Scan(&item.ID, &item.AccountID, &item.MailboxID, &item.MessageIDHeader, &item.FromAddr); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, item)
	}
	err = rows.Err()
	closeErr := rows.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, closeErr
	}
	groups := threadCopyGroups(candidates)
	mailboxIDs := threadCopyMailboxIDs(candidates, groups)
	if len(mailboxIDs) == 0 {
		return nil, nil
	}
	places, err := s.threadCopyPlaces(ctx, db, userID, mailboxIDs)
	if err != nil {
		return nil, err
	}
	addresses, err := s.accountAddressesForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	collapse := collapseThreadCopies(candidates, groups, places, addresses, messageID)
	drawn := messageID
	if standIn, ok := collapse.StandIn[messageID]; ok {
		drawn = standIn
	}
	same := map[int64]bool{}
	for _, id := range collapse.CopyIDs[drawn] {
		same[id] = true
	}
	var account int64
	for _, item := range candidates {
		if item.ID == messageID {
			account = item.AccountID
		}
	}
	out := make([]int64, 0, len(candidates))
	for _, item := range candidates {
		if item.ID == messageID {
			continue
		}
		if same[item.ID] || (item.AccountID == account && places[item.MailboxID].LabelView) {
			out = append(out, item.ID)
		}
	}
	return out, nil
}
