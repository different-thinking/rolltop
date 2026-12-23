// File overview: Tests for folding the copy the sender's account kept into the
// delivery of the same mail when a thread is drawn - mail the reader wrote from
// one of their accounts to another, or to themselves.

package store

import (
	"testing"
	"time"
)

const (
	senderAccount   = int64(7)
	receiverAccount = int64(8)
	senderSent      = int64(100)
	senderAllMail   = int64(101)
	senderInbox     = int64(102)
	senderTrash     = int64(103)
	senderOther     = int64(104)
	receiverInbox   = int64(200)
	receiverTrash   = int64(201)
	receiverLabel   = int64(202)
)

var senderCopyPlaces = map[int64]threadCopyPlace{
	senderSent:    {Role: "sent"},
	senderAllMail: {Role: "all", LabelView: true},
	senderInbox:   {Role: "inbox"},
	senderTrash:   {Role: "trash"},
	senderOther:   {},
	receiverInbox: {Role: "inbox"},
	receiverTrash: {Role: "trash"},
	receiverLabel: {},
}

var senderCopyAddresses = map[int64]map[string]bool{
	senderAccount:   {"me@private.test": true},
	receiverAccount: {"me@work.test": true},
}

func senderCopyRow(id, account, mailbox int64) MessageRecord {
	return MessageRecord{
		ID: id, AccountID: account, MailboxID: mailbox,
		MessageIDHeader: "<note@private.test>", FromAddr: "Me <me@private.test>",
	}
}

func rowByID(rows []MessageRecord, id int64) MessageRecord {
	for _, row := range rows {
		if row.ID == id {
			return row
		}
	}
	return MessageRecord{}
}

func TestFoldSenderCopies(t *testing.T) {
	sent := senderCopyRow(1, senderAccount, senderSent)
	allMail := senderCopyRow(2, senderAccount, senderAllMail)
	inbox := senderCopyRow(3, receiverAccount, receiverInbox)
	label := senderCopyRow(4, receiverAccount, receiverLabel)
	trash := senderCopyRow(5, receiverAccount, receiverTrash)
	selfInbox := senderCopyRow(6, senderAccount, senderInbox)
	forged := senderCopyRow(7, receiverAccount, receiverInbox)
	forged.FromAddr = "Somebody <somebody@elsewhere.test>"
	received := senderCopyRow(8, senderAccount, senderAllMail)
	received.FromAddr = "Somebody <somebody@elsewhere.test>"
	receivedInbox := senderCopyRow(9, receiverAccount, receiverInbox)
	receivedInbox.FromAddr = received.FromAddr
	sentTwice := senderCopyRow(10, senderAccount, senderSent)
	trashedSent := senderCopyRow(11, senderAccount, senderTrash)
	trashedNote := senderCopyRow(12, senderAccount, senderTrash)

	for _, tc := range []struct {
		name   string
		rows   []MessageRecord
		opened int64
		want   []int64
		copies []int64
	}{
		{"sent and delivered is one mail", []MessageRecord{sent, inbox}, 3, []int64{3}, []int64{3, 1}},
		{"nothing opened draws the delivery", []MessageRecord{sent, inbox}, 0, []int64{3}, []int64{3, 1}},
		{"opened from Sent draws the Sent copy", []MessageRecord{sent, inbox}, 1, []int64{1}, []int64{1, 3}},
		{"three rows are still one mail", []MessageRecord{sent, allMail, inbox}, 3, []int64{3}, []int64{3, 1, 2}},
		{"opened from All Mail stays with the sender's account", []MessageRecord{sent, allMail, inbox}, 2, []int64{1}, []int64{1, 2, 3}},
		{"All Mail alone holds the sender's copy", []MessageRecord{allMail, inbox}, 3, []int64{3}, []int64{3, 2}},
		{"a note to oneself in one account", []MessageRecord{sent, allMail, selfInbox}, 6, []int64{6}, []int64{6, 1, 2}},
		{"two folders of the receiver both stay", []MessageRecord{sent, inbox, label}, 4, []int64{3, 4}, []int64{4, 1}},
		{"a trashed delivery gives way to the Sent copy", []MessageRecord{sent, trash}, 0, []int64{1}, []int64{1, 5}},
		{"a trashed delivery that was opened is drawn", []MessageRecord{sent, trash}, 5, []int64{5}, []int64{5, 1}},
		{"another sender's mail under the same id stands beside it", []MessageRecord{sent, forged}, 7, []int64{1, 7}, nil},
		{"a second copy in Sent goes behind the first", []MessageRecord{sent, inbox, sentTwice}, 1, []int64{1}, []int64{1, 3, 10}},
		{"a deleted Sent copy is still the sender's", []MessageRecord{inbox, trashedSent}, 3, []int64{3}, []int64{3, 11}},
		{"a mail deleted at both ends is one mail", []MessageRecord{trash, trashedSent}, 11, []int64{11}, []int64{11, 5}},
		{"a note to oneself deleted twice is one mail", []MessageRecord{trashedSent, trashedNote}, 12, []int64{12}, []int64{12, 11}},
		{"mail somebody else sent both accounts is two deliveries", []MessageRecord{received, receivedInbox}, 9, []int64{8, 9}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collapse := collapseThreadCopies(tc.rows, threadCopyGroups(tc.rows), senderCopyPlaces, senderCopyAddresses, rowByID(tc.rows, tc.opened))
			if got := threadIDs(collapse.Messages); !sameIDs(got, tc.want) {
				t.Fatalf("drawn = %v, want %v", got, tc.want)
			}
			if tc.copies == nil {
				if len(collapse.CopyIDs) != 0 {
					t.Fatalf("copy ids = %v, want none", collapse.CopyIDs)
				}
				return
			}
			if got := collapse.CopyIDs[tc.copies[0]]; !sameIDs(got, tc.copies) {
				t.Fatalf("copy ids = %v, want %v", got, tc.copies)
			}
			for _, id := range tc.copies[1:] {
				if collapse.StandIn[id] != tc.copies[0] {
					t.Fatalf("stand-in for %d = %d, want %d", id, collapse.StandIn[id], tc.copies[0])
				}
			}
		})
	}
}

// The rest of a thread is drawn from where it was opened: the folder first, so
// deleting a conversation in Sent reaches all of its sent mails, then the
// account, so a reply leaves from the account the thread is read in.
func TestFoldDrawsTheCopyNearestToWhereTheThreadWasOpened(t *testing.T) {
	sent := senderCopyRow(1, senderAccount, senderSent)
	inbox := senderCopyRow(2, receiverAccount, receiverInbox)
	note := senderCopyRow(3, senderAccount, senderInbox)
	trashed := senderCopyRow(4, receiverAccount, receiverTrash)
	for _, tc := range []struct {
		name            string
		rows            []MessageRecord
		account, folder int64
		want            []int64
	}{
		{"the opened folder", []MessageRecord{sent, inbox}, senderAccount, senderSent, []int64{1}},
		{"the opened account", []MessageRecord{sent, inbox}, senderAccount, senderInbox, []int64{1}},
		{"the receiver's side", []MessageRecord{sent, inbox}, receiverAccount, receiverLabel, []int64{2}},
		{"the delivery within one account", []MessageRecord{sent, note}, senderAccount, senderOther, []int64{3}},
		{"Trash gives way when opened elsewhere", []MessageRecord{sent, trashed}, receiverAccount, receiverInbox, []int64{1}},
		{"Trash is kept when opened there", []MessageRecord{sent, trashed}, receiverAccount, receiverTrash, []int64{4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := MessageRecord{ID: 99, AccountID: tc.account, MailboxID: tc.folder}
			collapse := collapseThreadCopies(tc.rows, threadCopyGroups(tc.rows), senderCopyPlaces, senderCopyAddresses, opened)
			if got := threadIDs(collapse.Messages); !sameIDs(got, tc.want) {
				t.Fatalf("drawn = %v, want %v", got, tc.want)
			}
		})
	}
}

// A provider that files sent mail by itself leaves a second copy beside the one
// Rolltop saved. The drawn row names it, so deleting the mail can take both.
func TestCollapseNamesTheCopiesInTheDrawnFolder(t *testing.T) {
	rows := []MessageRecord{
		senderCopyRow(1, senderAccount, senderSent),
		senderCopyRow(2, senderAccount, senderSent),
		senderCopyRow(3, receiverAccount, receiverInbox),
	}
	fromSent := collapseThreadCopies(rows, threadCopyGroups(rows), senderCopyPlaces, senderCopyAddresses, rows[0])
	if got := fromSent.FolderCopyIDs[1]; !sameIDs(got, []int64{1, 2}) {
		t.Fatalf("folder copies drawn from Sent = %v, want both Sent rows", got)
	}
	fromInbox := collapseThreadCopies(rows, threadCopyGroups(rows), senderCopyPlaces, senderCopyAddresses, rows[2])
	if len(fromInbox.FolderCopyIDs) != 0 {
		t.Fatalf("folder copies drawn from the Inbox = %v, want none", fromInbox.FolderCopyIDs)
	}
}

// The whole path against stored rows: a mail one account sent to another is
// drawn once, detection leaves both rows visible in their own folders, and the
// star handler is told about the copy at the other end.
func TestMailBetweenTwoOwnAccountsIsDrawnOnce(t *testing.T) {
	f := newLabelViewFixture(t)
	sentFolder := f.mailbox(t, "[Gmail]/Gesendet", "sent")
	when := time.Now().UTC().Truncate(time.Second)
	sent := f.storeCopy(t, sentFolder, "<note@gmail.test>", "msgid:note", when)

	other, err := f.db.CreateMailAccount(f.ctx, MailAccount{
		UserID: f.userID, Email: "owner@work.test", Host: "imap.work.test", Port: 993,
		Username: "owner@work.test", EncryptedPassword: "secret", UseTLS: true, Mailbox: "*",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.account = other.ID
	workInbox := f.mailbox(t, "INBOX", "inbox")
	delivered := f.storeCopy(t, workInbox, "<note@gmail.test>", "msgid:note", when)

	collapse := f.collapseThread(t, delivered)
	if got := threadIDs(collapse.Messages); !sameIDs(got, []int64{delivered.ID}) {
		t.Fatalf("drawn = %v, want only the delivery %d", got, delivered.ID)
	}
	if got := f.collapseThread(t, sent); !sameIDs(threadIDs(got.Messages), []int64{sent.ID}) {
		t.Fatalf("drawn from Sent = %v, want only the Sent copy %d", threadIDs(got.Messages), sent.ID)
	}
	// Taking a star off reaches the other end, putting one on does not.
	for id, want := range map[int64]int64{delivered.ID: sent.ID, sent.ID: delivered.ID} {
		if got := f.starCopies(t, id, false); !sameIDs(got, []int64{want}) {
			t.Fatalf("clearing %d reaches %v, want %d", id, got, want)
		}
		if got := f.starCopies(t, id, true); len(got) != 0 {
			t.Fatalf("starring %d reaches %v, want no other row", id, got)
		}
	}

	// Filed in a second folder of the receiver, the Sent copy can be drawn
	// behind either row, so clearing it has to reach both.
	label := f.storeCopy(t, f.mailbox(t, "Notizen", ""), "<note@gmail.test>", "msgid:note", when)
	if got := f.starCopies(t, sent.ID, false); !sameIDs(got, []int64{delivered.ID, label.ID}) {
		t.Fatalf("clearing the Sent copy reaches %v, want both of the receiver's rows", got)
	}
	if got := f.starCopies(t, label.ID, false); !sameIDs(got, []int64{sent.ID}) {
		t.Fatalf("clearing one of the receiver's rows reaches %v, want only the Sent copy", got)
	}
}

// Two people who receive the same mail hold the same Message-ID, and the lookup
// goes by exactly that across accounts. It must never leave the user.
func TestStarCopyIDsStayWithinOneUser(t *testing.T) {
	f := newLabelViewFixture(t)
	when := time.Now().UTC().Truncate(time.Second)
	sent := f.storeCopy(t, f.mailbox(t, "[Gmail]/Gesendet", "sent"), "<shared@gmail.test>", "msgid:shared", when)
	inbox := f.storeCopy(t, f.inbox, "<shared@gmail.test>", "msgid:shared", when)

	other, err := f.db.CreateUser(f.ctx, "other@example.test", "Other", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	account, err := f.db.CreateMailAccount(f.ctx, MailAccount{
		UserID: other.ID, Email: "other@gmail.test", Host: "imap.gmail.test", Port: 993,
		Username: "other@gmail.test", EncryptedPassword: "secret", UseTLS: true, Mailbox: "*",
	})
	if err != nil {
		t.Fatal(err)
	}
	owner := *f
	f.userID, f.account = other.ID, account.ID
	foreign := f.storeCopy(t, f.mailbox(t, "INBOX", "inbox"), "<shared@gmail.test>", "msgid:shared", when)
	foreignView := f.storeCopy(t, f.mailbox(t, "[Gmail]/All Mail", "all"), "<shared@gmail.test>", "msgid:shared", when)

	if got := owner.starCopies(t, sent.ID, false); !sameIDs(got, []int64{inbox.ID}) {
		t.Fatalf("owner's copies = %v, want only %d", got, inbox.ID)
	}
	if got := f.starCopies(t, foreign.ID, false); !sameIDs(got, []int64{foreignView.ID}) {
		t.Fatalf("other user's copies = %v, want only %d", got, foreignView.ID)
	}
	if got := f.starCopies(t, sent.ID, false); len(got) != 0 {
		t.Fatalf("other user reached %v through a message that is not theirs", got)
	}
}

func (f *labelViewFixture) starCopies(t *testing.T, messageID int64, starred bool) []int64 {
	t.Helper()
	copies, err := f.db.StarCopyIDsForMessage(f.ctx, f.userID, messageID, starred)
	if err != nil {
		t.Fatal(err)
	}
	return copies
}
