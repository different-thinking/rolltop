package web

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"syscall"
	"testing"

	"rolltop/backend/blob"
	"rolltop/backend/googletoken"
	"rolltop/backend/netguard"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
	"rolltop/backend/syncer"
)

// submissionSender counts what an SMTP server was offered and answers as told.
type submissionSender struct {
	captureSender
	err    error
	onSend func(ctx context.Context)
}

func (s *submissionSender) Send(ctx context.Context, account store.MailAccount, msg smtpclient.Message) ([]byte, error) {
	if s.onSend != nil {
		s.onSend(ctx)
	}
	raw, err := s.captureSender.Send(ctx, account, msg)
	if s.err != nil {
		return nil, s.err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return raw, err
}

type submissionFixture struct {
	t      *testing.T
	db     *store.Store
	blobs  *blob.Store
	syncer *syncer.Service
	sender *submissionSender
	server *Server
}

func newSubmissionFixture(t *testing.T) *submissionFixture {
	t.Helper()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &submissionFixture{t: t, db: db, blobs: blob.New(t.TempDir()), sender: &submissionSender{}}
	f.syncer = &syncer.Service{Store: db, Blobs: f.blobs, Fetcher: &captureAppendFetcher{nextUID: 1, uidValidity: 7}}
	f.restart()
	return f
}

// restart is a new process on the same database: everything held in memory is gone.
func (f *submissionFixture) restart() {
	f.server = &Server{store: f.db, blobs: f.blobs, sender: f.sender, syncer: f.syncer, syncRunner: syncer.NewRunner(nil),
		masterKey: []byte("0123456789abcdef0123456789abcdef")}
}

func (f *submissionFixture) user(email string) store.User {
	f.t.Helper()
	ctx := context.Background()
	user, err := f.db.CreateUser(ctx, email, "Me", "hash", false)
	if err != nil {
		f.t.Fatal(err)
	}
	account, err := f.db.UpsertMailAccount(ctx, store.MailAccount{UserID: user.ID, Email: email, Host: "imap.example.test", Port: 993,
		Username: email, EncryptedPassword: "encrypted", UseTLS: true, Mailbox: "INBOX"})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.db.CreateSMTPAccount(ctx, store.SMTPAccount{UserID: user.ID, Label: "SMTP", Host: "smtp.example.test", Port: 587,
		Username: email, EncryptedPassword: "encrypted", UseTLS: true}); err != nil {
		f.t.Fatal(err)
	}
	sent, err := f.db.GetOrCreateMailboxWithRole(ctx, user.ID, account.ID, "Sent", "sent")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.UpdateMailboxRemoteStatus(ctx, user.ID, sent.ID, 0, 0, 1, 7); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.db.CreateContact(ctx, user.ID, store.Contact{DisplayName: "Me", IsMe: true, IsPrimary: true,
		Emails: []store.ContactEmail{{Email: email, IsPrimary: true}}}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.db.EnsureMailIdentityForEmail(ctx, user.ID, email); err != nil {
		f.t.Fatal(err)
	}
	return user
}

// send posts the composer's request under a name; ctx is the browser's connection.
func (f *submissionFixture) send(ctx context.Context, userID int64, id string) (int, map[string]any) {
	f.t.Helper()
	body, _ := json.Marshal(map[string]any{"to": "you@example.test", "subject": "Hello", "body": "text"})
	req := repeatedRequest(f.server, userID, "/api/compose", id)
	next := httptest.NewRequest(http.MethodPost, "/api/compose", bytes.NewReader(body))
	next.Header = req.Header
	next.Header.Set("Content-Type", "application/json")
	parent := context.WithValue(ctx, userContextKey, req.Context().Value(userContextKey))
	res := httptest.NewRecorder()
	f.server.answerOnce(res, next.WithContext(parent), f.server.apiCompose)
	var out map[string]any
	_ = json.Unmarshal(res.Body.Bytes(), &out)
	return res.Code, out
}

func TestNamedSendGoesOutOnceAcrossRepeatsAndRestarts(t *testing.T) {
	f := newSubmissionFixture(t)
	me, other := f.user("me@example.test"), f.user("other@example.test")
	ctx := context.Background()
	for i := range 3 {
		if i == 2 {
			f.restart()
		}
		if code, out := f.send(ctx, me.ID, "submission-1"); code != http.StatusOK || out["ok"] != true {
			t.Fatalf("attempt %d = %d %v", i, code, out)
		}
	}
	if f.sender.count != 1 {
		t.Fatalf("SMTP was offered the message %d times, want 1", f.sender.count)
	}
	// Another message of theirs, the same name from another user, and a send
	// without a name are all sends of their own.
	for i, send := range []struct {
		userID int64
		id     string
	}{{me.ID, "submission-2"}, {other.ID, "submission-1"}, {me.ID, ""}} {
		if code, out := f.send(ctx, send.userID, send.id); code != http.StatusOK {
			t.Fatalf("send %d = %d %v", i, code, out)
		}
		if f.sender.count != i+2 {
			t.Fatalf("SMTP count = %d after send %d", f.sender.count, i)
		}
	}
}

func TestNamedSendFinishesWithoutItsBrowser(t *testing.T) {
	f := newSubmissionFixture(t)
	me := f.user("me@example.test")
	browser, hangUp := context.WithCancel(context.Background())
	f.sender.onSend = func(context.Context) { hangUp() }
	f.send(browser, me.ID, "submission-1")
	f.sender.onSend = nil
	if code, out := f.send(context.Background(), me.ID, "submission-1"); code != http.StatusOK || f.sender.count != 1 {
		t.Fatalf("repeat = %d %v after %d sends, want the first send's answer", code, out, f.sender.count)
	}
}

func TestNamedSendMayBeRepeatedAfterARefusal(t *testing.T) {
	f := newSubmissionFixture(t)
	me := f.user("me@example.test")
	f.sender.err = errors.New("550 mailbox unavailable")
	if code, out := f.send(context.Background(), me.ID, "submission-1"); code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "550") {
		t.Fatalf("refused send = %d %v", code, out)
	}
	f.sender.err = nil
	if code, out := f.send(context.Background(), me.ID, "submission-1"); code != http.StatusOK || f.sender.count != 2 {
		t.Fatalf("send after a refusal = %d %v, count %d", code, out, f.sender.count)
	}
}

func TestNamedSendOfUnknownOutcomeIsNeverRepeated(t *testing.T) {
	f := newSubmissionFixture(t)
	me := f.user("me@example.test")
	f.sender.err = &smtpclient.DeliveryUnknownError{}
	unconfirmed := func(step string) {
		t.Helper()
		if code, out := f.send(context.Background(), me.ID, "submission-1"); code != http.StatusConflict || out["code"] != sendUnconfirmedCode {
			t.Fatalf("%s = %d %v, want %s", step, code, out, sendUnconfirmedCode)
		}
		if f.sender.count != 1 {
			t.Fatalf("%s: SMTP was offered the message %d times, want 1", step, f.sender.count)
		}
	}
	unconfirmed("the send itself")
	f.sender.err = nil
	unconfirmed("a repeat")
	f.restart()
	unconfirmed("a repeat after a restart")
}

func TestSendIsAnsweredForWhatItWasRefusedOver(t *testing.T) {
	f := newSubmissionFixture(t)
	me := f.user("me@example.test")
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	login := func(err error) error {
		return googletoken.AuthError{Err: fmt.Errorf("authenticate to SMTP server: %w", err)}
	}
	for index, test := range []struct {
		err  error
		code any
	}{
		{fmt.Errorf("connect to SMTP server smtp.example.test:587: %w", refused), sendDeferredCode},
		{fmt.Errorf("SMTP hello: %w", io.EOF), sendDeferredCode},
		{fmt.Errorf("start SMTP TLS: %w", context.DeadlineExceeded), sendDeferredCode},
		{&textproto.Error{Code: 421, Msg: "Service not available"}, sendDeferredCode},
		{fmt.Errorf("SMTP RCPT TO: %w", &textproto.Error{Code: 451, Msg: "Try again later"}), sendDeferredCode},
		{login(io.EOF), sendDeferredCode},
		{fmt.Errorf("%w: %w", errSendNotScheduled, context.DeadlineExceeded), sendDeferredCode},

		{fmt.Errorf("SMTP RCPT TO: %w", &textproto.Error{Code: 550, Msg: "No such user"}), nil},
		{login(&textproto.Error{Code: 535, Msg: "Bad credentials"}), nil},
		{login(&textproto.Error{Code: 454, Msg: "Temporary authentication failure"}), nil},
		{fmt.Errorf("connect to SMTP server 10.0.0.1:25: %w", &net.OpError{Op: "dial", Net: "tcp", Err: netguard.ErrPrivateMailServer}), nil},
		{fmt.Errorf("start SMTP TLS: %w", &tls.CertificateVerificationError{Err: errors.New("x509: certificate has expired")}), nil},
		{errors.New("SMTP server does not advertise STARTTLS"), nil},
	} {
		f.sender.err = test.err
		code, out := f.send(context.Background(), me.ID, fmt.Sprintf("submission-%d", index))
		if code != http.StatusBadRequest || out["code"] != test.code || out["error"] == "" {
			t.Errorf("%v = %d %v, want code %v", test.err, code, out, test.code)
		}
	}
	// What waited is still the same message and goes out under the same name.
	f.sender.err = nil
	if code, out := f.send(context.Background(), me.ID, "submission-0"); code != http.StatusOK {
		t.Fatalf("send after the outage = %d %v", code, out)
	}
}

func TestTakenSendNameIsNotARefusal(t *testing.T) {
	res := httptest.NewRecorder()
	writeSendFailure(res, composeForm{submissionID: "submission-1"}, errSubmissionClaimed)
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), sendUnconfirmedCode) {
		t.Fatalf("answer = %d %s, want %s", res.Code, res.Body, sendUnconfirmedCode)
	}
}

func TestComposeSubmissionIDTakesOnlyNamesItCanKeep(t *testing.T) {
	for header, want := range map[string]string{
		"0123456789abcdef": "0123456789abcdef", " submission-1 ": "submission-1",
		"short": "", strings.Repeat("a", 65): "", "with space here": "", "null\x00byte-in-it": "",
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/compose", nil)
		req.Header.Set(repeatedRequestHeader, header)
		if got := composeSubmissionID(req); got != want {
			t.Errorf("composeSubmissionID(%q) = %q, want %q", header, got, want)
		}
	}
}
