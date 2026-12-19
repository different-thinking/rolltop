package syncer

import (
	"context"
	"strings"
	"testing"

	"rolltop/backend/plugins"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

type noticeTestSender struct {
	envelopes []store.MailAccount
	sent      []smtpclient.Message
}

func (s *noticeTestSender) Send(_ context.Context, envelope store.MailAccount, msg smtpclient.Message) ([]byte, error) {
	s.envelopes = append(s.envelopes, envelope)
	s.sent = append(s.sent, msg)
	return nil, nil
}

// A notice goes from the reader's own identity to that same address, through
// that identity's outgoing server, and says it was generated automatically.
func TestUserNoticeIsMailedToTheReaderThemselves(t *testing.T) {
	ctx := context.Background()
	fixture := newMoveTestFixture(t)
	smtpAccount, err := fixture.store.CreateSMTPAccount(ctx, store.SMTPAccount{
		UserID: fixture.userID, Label: "Outgoing", Host: "smtp.example.test", Port: 587,
		Username: "reader@example.test", EncryptedPassword: "encrypted-test-value", UseTLS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.CreateMailIdentityForUser(ctx, fixture.userID, store.MailIdentity{
		Email: "reader@example.test", DisplayName: "Reader",
		IMAPAccountID: fixture.account.ID, SMTPAccountID: smtpAccount.ID,
	}); err != nil {
		t.Fatal(err)
	}
	sender := &noticeTestSender{}
	fixture.service.Sender = sender

	err = fixture.service.SendUserNotice(ctx, fixture.userID, plugins.UserNotice{
		Subject: "Forwarding stopped\r\nBcc: someone@example.test", BodyText: "The login was refused.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(sender.sent))
	}
	msg := sender.sent[0]
	if len(msg.To) != 1 || !strings.Contains(msg.To[0], "reader@example.test") || !strings.Contains(msg.From, "reader@example.test") {
		t.Fatalf("from %q to %v, want the reader's own address both ways", msg.From, msg.To)
	}
	if len(msg.Cc)+len(msg.Bcc) != 0 || strings.ContainsAny(msg.Subject, "\r\n") {
		t.Fatalf("notice named another recipient or kept a line break in the subject: %+v", msg)
	}
	if sender.envelopes[0].SMTPAccountID != smtpAccount.ID {
		t.Fatalf("sent through smtp account %d, want the identity's %d", sender.envelopes[0].SMTPAccountID, smtpAccount.ID)
	}
	auto, marked := false, false
	for _, header := range msg.ExtraHeaders {
		if header.Name == "Auto-Submitted" && header.Value == "auto-generated" {
			auto = true
		}
		if header.Name == plugins.UserNoticeHeader {
			marked = true
		}
	}
	if !auto || !marked {
		t.Fatalf("the notice is not marked Auto-Submitted and %s: %+v", plugins.UserNoticeHeader, msg.ExtraHeaders)
	}
}

// A primary address whose outgoing server cannot be used is still the inbox the
// reader reads: the notice goes there, sent through the identity that can send.
func TestUserNoticeGoesToThePrimaryAddressWhateverSendsIt(t *testing.T) {
	ctx := context.Background()
	fixture := newMoveTestFixture(t)
	if _, err := fixture.store.CreateMailIdentityForUser(ctx, fixture.userID, store.MailIdentity{
		Email: "primary@example.test", DisplayName: "Reader", IsPrimary: true,
		IMAPAccountID: fixture.account.ID,
	}); err != nil {
		t.Fatal(err)
	}
	smtpAccount, err := fixture.store.CreateSMTPAccount(ctx, store.SMTPAccount{
		UserID: fixture.userID, Label: "Outgoing", Host: "smtp.example.test", Port: 587,
		Username: "second@example.test", EncryptedPassword: "encrypted-test-value", UseTLS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.store.CreateMailIdentityForUser(ctx, fixture.userID, store.MailIdentity{
		Email: "second@example.test", DisplayName: "Reader",
		IMAPAccountID: fixture.account.ID, SMTPAccountID: smtpAccount.ID,
	}); err != nil {
		t.Fatal(err)
	}
	// The primary address names an outgoing server that is gone.
	if _, err := fixture.store.DB().Exec(`UPDATE mail_identities SET smtp_account_id = 999999 WHERE user_id = ? AND lower(email) = ?`,
		fixture.userID, "primary@example.test"); err != nil {
		t.Fatal(err)
	}
	sender := &noticeTestSender{}
	fixture.service.Sender = sender
	if err := fixture.service.SendUserNotice(ctx, fixture.userID, plugins.UserNotice{Subject: "x", BodyText: "y"}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("sent %d, want 1", len(sender.sent))
	}
	msg := sender.sent[0]
	if len(msg.To) != 1 || !strings.Contains(msg.To[0], "primary@example.test") || !strings.Contains(msg.From, "second@example.test") {
		t.Fatalf("from %q to %v, want from the identity that can send to the primary address", msg.From, msg.To)
	}
	if sender.envelopes[0].SMTPAccountID != smtpAccount.ID {
		t.Fatalf("sent through smtp account %d, want %d", sender.envelopes[0].SMTPAccountID, smtpAccount.ID)
	}
}

func TestUserNoticeWithoutAnIdentityIsRefused(t *testing.T) {
	fixture := newMoveTestFixture(t)
	sender := &noticeTestSender{}
	fixture.service.Sender = sender
	err := fixture.service.SendUserNotice(context.Background(), fixture.userID, plugins.UserNotice{Subject: "x", BodyText: "y"})
	if err == nil || len(sender.sent) != 0 {
		t.Fatalf("err = %v, sent = %d; want a refusal and nothing sent", err, len(sender.sent))
	}
}
