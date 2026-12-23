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
	receiverInbox   = int64(200)
	receiverTrash   = int64(201)
	receiverLabel   = int64(202)
)

var senderCopyPlaces = map[int64]threadCopyPlace{
	senderSent:    {Role: "sent"},
	senderAllMail: {Role: "all", LabelView: true},
	senderInbox:   {Role: "inbox"},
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
		{"mail somebody else sent both accounts is two deliveries", []MessageRecord{received, receivedInbox}, 9, []int64{8, 9}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			collapse := collapseThreadCopies(tc.rows, threadCopyGroups(tc.rows), senderCopyPlaces, senderCopyAddresses, tc.opened)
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
	for id, want := range map[int64]int64{delivered.ID: sent.ID, sent.ID: delivered.ID} {
		copies, err := f.db.ThreadCopyIDsForMessage(f.ctx, f.userID, id)
		if err != nil {
			t.Fatal(err)
		}
		if !sameIDs(copies, []int64{want}) {
			t.Fatalf("copies of %d = %v, want %d", id, copies, want)
		}
	}
}
