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
	"slices"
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
	// mail, and leaving one behind leaves the conversation unread in the list
	// after the reader has read it.
	CopyIDs map[int64][]int64
	// FolderCopyIDs narrows CopyIDs to the rows in the drawn row's own folder and
	// holds an entry only where that is more than one: a provider that files sent
	// mail by itself leaves a second copy beside the one Rolltop saved. Filing
	// the drawn message has to take those along, or the mail is still in the
	// folder it was just deleted from.
	FolderCopyIDs map[int64][]int64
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
// opened is the row the thread was opened from, the zero record when there is
// none. A thread holding no Message-ID twice - which is nearly every thread - is
// returned as it came, without a query.
func (s *Store) CollapseThreadCopies(ctx context.Context, userID int64, opened MessageRecord, messages []MessageRecord) (ThreadCopyCollapse, error) {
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
	return collapseThreadCopies(messages, groups, places, addresses, opened), nil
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

// senderCopyRows names the rows that are the sender's copies of one mail, and the
// address they were sent from. Rows from another address are left out: a
// Message-ID is the sender's to choose, so the id alone does not make two rows
// one mail.
//
// A sent mail the reader deleted lies in Trash, where nothing but its sender
// tells it from a delivery that was thrown away. So Trash is asked only when no
// row still sits where sent mail is kept, and only for one row - of a note to
// oneself deleted at both ends, the other is the delivery.
func senderCopyRows(messages []MessageRecord, rows []drawnThreadCopy, places map[int64]threadCopyPlace, addresses map[int64]map[string]bool) (string, map[int]bool) {
	sender := ""
	sent := map[int]bool{}
	for row := range rows {
		msg := messages[rows[row].drawn]
		identity := SenderIdentity(msg.FromAddr)
		if identity == "" || (sender != "" && identity != sender) || !isSenderCopy(msg, places[msg.MailboxID], addresses) {
			continue
		}
		sender = identity
		sent[row] = true
	}
	if len(sent) > 0 {
		return sender, sent
	}
	for row := range rows {
		msg := messages[rows[row].drawn]
		identity := SenderIdentity(msg.FromAddr)
		if places[msg.MailboxID].Role == "trash" && addresses[msg.AccountID][identity] {
			return identity, map[int]bool{row: true}
		}
	}
	return "", nil
}

// foldSenderCopies folds the copy the sender kept into the delivery of the same
// mail, which is what a reader writing from one of their accounts to another has
// in front of them: one mail, held by both ends.
//
// Exactly one delivery takes part. Several are several deliveries, or several
// folders the reader filed the message in, and those stay drawn. A delivery that
// names a different sender is not taken for the reader's own mail and stands
// beside it. That is not proof: whoever knows a sent mail's Message-ID can write
// the reader's address into From as well, and no stored header tells the two
// apart. What such a mail reaches is this one thread view - the real copy keeps
// its row in Sent and is the one drawn when it is opened from there.
//
// Which end is drawn follows the place the thread was opened from, because the
// drawn row is what the reader acts on: Delete and Archive reach the drawn rows
// of the opened folder, and Reply sends from the drawn row's account. So the row
// the reader opened comes first, then one in the same folder, then one in the
// same account, and only then the delivery. A row in Trash or Junk gives way to
// one still in its place unless that is where the thread was opened.
func foldSenderCopies(messages []MessageRecord, rows []drawnThreadCopy, places map[int64]threadCopyPlace, addresses map[int64]map[string]bool, opened MessageRecord) []drawnThreadCopy {
	sender, sent := senderCopyRows(messages, rows, places, addresses)
	if len(sent) == 0 {
		return rows
	}
	// distance ranks a row by how far it is from where the thread was opened.
	distance := func(row int) int {
		drawn := messages[rows[row].drawn]
		if opened.ID != 0 {
			if drawn.ID == opened.ID {
				return 0
			}
			for _, i := range rows[row].hidden {
				if messages[i].ID == opened.ID {
					return 0
				}
			}
			if drawn.MailboxID == opened.MailboxID {
				return 1
			}
		}
		if role := places[drawn.MailboxID].Role; role == "trash" || role == "junk" {
			return 4
		}
		if opened.ID != 0 && drawn.AccountID == opened.AccountID {
			return 2
		}
		return 3
	}
	delivery := -1
	for row := range rows {
		msg := messages[rows[row].drawn]
		if sent[row] || places[msg.MailboxID].Role == "drafts" || SenderIdentity(msg.FromAddr) != sender {
			continue
		}
		if delivery < 0 || distance(row) < distance(delivery) {
			delivery = row
		}
	}
	if delivery < 0 {
		return rows
	}
	drawn := delivery
	for row := range rows {
		if sent[row] && distance(row) < distance(drawn) {
			drawn = row
		}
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
func collapseThreadCopies(messages []MessageRecord, groups map[string][]int, places map[int64]threadCopyPlace, addresses map[int64]map[string]bool, opened MessageRecord) ThreadCopyCollapse {
	collapse := ThreadCopyCollapse{Messages: messages}
	drop := map[int]bool{}
	copies := map[int64][]int64{}
	folderCopies := map[int64][]int64{}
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
		for _, row := range foldSenderCopies(messages, rows, places, addresses, opened) {
			if len(row.hidden) == 0 {
				continue
			}
			keep := messages[row.drawn]
			ids := []int64{keep.ID}
			inFolder := []int64{keep.ID}
			for _, i := range row.hidden {
				drop[i] = true
				standIn[messages[i].ID] = keep.ID
				ids = append(ids, messages[i].ID)
				if messages[i].MailboxID == keep.MailboxID {
					inFolder = append(inFolder, messages[i].ID)
				}
				// The list ANDs read state and ORs stars across the same copies
				// (dedupeConversationMessages), so a thread that merged them any
				// other way would disagree with the row the reader clicked.
				keep.IsRead = keep.IsRead && messages[i].IsRead
				keep.IsStarred = keep.IsStarred || messages[i].IsStarred
				keep.HasAttachments = keep.HasAttachments || messages[i].HasAttachments
			}
			merged[row.drawn] = keep
			copies[keep.ID] = ids
			if len(inFolder) > 1 {
				folderCopies[keep.ID] = inFolder
			}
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
	collapse.FolderCopyIDs = folderCopies
	collapse.StandIn = standIn
	return collapse
}

// StarCopyIDsForMessage lists the other rows a star change on one message has to
// reach, and setting one reaches fewer than taking one off.
//
// The rows a label view of the account holds are the same Gmail message, so both
// directions reach them. Any other copy is a message of its own on its server.
// Setting leaves those alone: one starred copy is enough for the lists, which OR
// the flag, and a flag put on a copy nobody touched is one the reader cannot take
// off again from another mail app. Clearing reaches every row a thread folds
// together with this one, whichever end the thread is opened from, because a
// star left on a row nothing draws is one the reader cannot clear.
func (s *Store) StarCopyIDsForMessage(ctx context.Context, userID, messageID int64, starred bool) ([]int64, error) {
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
	reach := map[int64]bool{}
	if !starred {
		addresses, err := s.accountAddressesForUser(ctx, userID)
		if err != nil {
			return nil, err
		}
		// Which delivery a Sent copy is folded with depends on the row the
		// thread was opened from, so every row is asked in turn.
		for _, opened := range candidates {
			collapse := collapseThreadCopies(candidates, groups, places, addresses, opened)
			for _, ids := range collapse.CopyIDs {
				if !slices.Contains(ids, messageID) {
					continue
				}
				for _, id := range ids {
					reach[id] = true
				}
			}
		}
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
		if reach[item.ID] || (item.AccountID == account && places[item.MailboxID].LabelView) {
			out = append(out, item.ID)
		}
	}
	return out, nil
}
