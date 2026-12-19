// File overview: Plain-text notices a background plugin mails to the reader.

package syncer

import (
	"context"
	"errors"
	"strings"
	"time"

	"rolltop/backend/plugins"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

// maxUserNoticeBytes bounds a notice's text: it is a short report, never a
// carrier for message content.
const maxUserNoticeBytes = 64 << 10

// SendUserNotice mails a notice from the reader's primary sending identity to
// that same address. It never names another recipient: a plugin decides what
// to say, not to whom. The notice is marked Auto-Submitted so an auto-reply
// on the reader's own mailbox does not answer it.
func (s *Service) SendUserNotice(ctx context.Context, userID int64, notice plugins.UserNotice) error {
	if s == nil || s.Sender == nil || s.Store == nil {
		return errors.New("SMTP sending is not configured")
	}
	subject := strings.Join(strings.Fields(notice.Subject), " ")
	body := strings.TrimSpace(notice.BodyText)
	if subject == "" || body == "" {
		return errors.New("a notice needs a subject and a text")
	}
	if len(body) > maxUserNoticeBytes {
		return errors.New("the notice is too long")
	}
	identity, recipient, smtpAccount, err := s.noticeIdentity(ctx, userID)
	if err != nil {
		return err
	}
	out := smtpclient.Message{
		From:      mailAddressHeader("Rolltop", identity.Email),
		To:        []string{mailAddressHeader(recipient.DisplayName, recipient.Email)},
		Subject:   subject,
		BodyText:  body + "\n",
		MessageID: smtpclient.NewMessageID(identity.Email),
		Date:      time.Now(),
		ExtraHeaders: []smtpclient.Header{
			{Name: "Auto-Submitted", Value: "auto-generated"},
			{Name: "X-Auto-Response-Suppress", Value: "All"},
			{Name: plugins.UserNoticeHeader, Value: "1"},
		},
	}
	envelope := store.MailAccount{
		UserID:                smtpAccount.UserID,
		Email:                 identity.Email,
		SMTPAccountID:         smtpAccount.ID,
		SMTPHost:              smtpAccount.Host,
		SMTPPort:              smtpAccount.Port,
		SMTPUsername:          smtpAccount.Username,
		EncryptedSMTPPassword: smtpAccount.EncryptedPassword,
		SMTPUseTLS:            smtpAccount.UseTLS,
		AuthType:              smtpAccount.AuthType,
		GoogleConnectionID:    smtpAccount.GoogleConnectionID,
	}
	// The copy delivered to the inbox stays visible -- Inbox is exempt from the
	// outgoing-copy rule -- while the provider's own Sent or All Mail copy of
	// it is recognised as mail this installation sent, as for every send.
	if identity.IMAPAccountID > 0 {
		if err := s.Store.RecordOutgoingMessageID(ctx, userID, identity.IMAPAccountID, out.MessageID); err != nil {
			return err
		}
	}
	_, err = s.Sender.Send(ctx, envelope, out)
	return err
}

// noticeIdentity answers who sends a notice and who receives it. It is
// received at the reader's primary address -- the first identity in the order
// the From menu offers them -- and sent from that identity when it can send,
// otherwise from the first one that can: a primary address without an
// outgoing server is still the inbox the reader reads.
func (s *Service) noticeIdentity(ctx context.Context, userID int64) (sender, recipient store.MailIdentity, smtpAccount store.SMTPAccount, err error) {
	identities, err := s.Store.ListMailIdentitiesForUser(ctx, userID)
	if err != nil {
		return sender, recipient, smtpAccount, err
	}
	found := false
	for _, identity := range identities {
		if strings.TrimSpace(identity.Email) == "" {
			continue
		}
		if recipient.Email == "" {
			recipient = identity
		}
		if found || identity.SMTPAccountID <= 0 {
			continue
		}
		account, lookupErr := s.Store.GetSMTPAccountForUser(ctx, userID, identity.SMTPAccountID)
		if lookupErr == nil {
			sender, smtpAccount, found = identity, account, true
		}
	}
	if !found {
		return sender, recipient, smtpAccount, errors.New("no sending identity is configured to mail notices from")
	}
	return sender, recipient, smtpAccount, nil
}
