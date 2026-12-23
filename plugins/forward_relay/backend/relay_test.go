package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"net/textproto"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"rolltop/backend/googletoken"
	"rolltop/backend/imapclient"
	"rolltop/backend/plugins"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
	"rolltop/backend/syncer"
)

var testMasterKey = []byte("0123456789abcdef0123456789abcdef")

// fakeMailbox stands in for the watched IMAP folder.
type fakeMailbox struct {
	mu          sync.Mutex
	uidValidity uint32
	uidNext     uint32
	messages    map[uint32]syncer.FetchedMessage
	loginErr    error
	searches    int
}

func newFakeMailbox(validity uint32) *fakeMailbox {
	return &fakeMailbox{uidValidity: validity, uidNext: 1, messages: map[uint32]syncer.FetchedMessage{}}
}

func (m *fakeMailbox) deliver(raw string, arrived time.Time) uint32 {
	m.mu.Lock()
	defer m.mu.Unlock()
	uid := m.uidNext
	m.uidNext++
	m.messages[uid] = syncer.FetchedMessage{UID: uid, UIDValidity: m.uidValidity, InternalDate: arrived, Raw: []byte(raw)}
	return uid
}

// renumber is what a server does when it recreates a folder: every message
// keeps its content under a new UIDVALIDITY and new UIDs.
func (m *fakeMailbox) renumber(validity uint32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old := m.messages
	keys := make([]uint32, 0, len(old))
	for uid := range old {
		keys = append(keys, uid)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	m.uidValidity, m.uidNext, m.messages = validity, 1, map[uint32]syncer.FetchedMessage{}
	for _, uid := range keys {
		msg := old[uid]
		msg.UID, msg.UIDValidity = m.uidNext, validity
		m.messages[m.uidNext] = msg
		m.uidNext++
	}
}

func (m *fakeMailbox) SearchMailboxUIDsSince(_ context.Context, _ store.MailAccount, _ string, afterUID uint32, since time.Time) (imapclient.MailboxUIDSearch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.searches++
	if m.loginErr != nil {
		return imapclient.MailboxUIDSearch{}, m.loginErr
	}
	out := imapclient.MailboxUIDSearch{UIDValidity: m.uidValidity, UIDNext: m.uidNext}
	if afterUID == ^uint32(0) {
		return out, nil
	}
	day := since.Truncate(24 * time.Hour)
	var highest uint32
	for uid, msg := range m.messages {
		if uid > highest {
			highest = uid
		}
		if uid > afterUID && (since.IsZero() || !msg.InternalDate.Before(day)) {
			out.UIDs = append(out.UIDs, uid)
		}
	}
	// "UID SEARCH UID n:*" with nothing above n answers the highest UID in
	// the folder, because "*" is that UID and a range reads either way round.
	if len(out.UIDs) == 0 && highest > 0 && since.IsZero() {
		out.UIDs = []uint32{highest}
	}
	sort.Slice(out.UIDs, func(i, j int) bool { return out.UIDs[i] < out.UIDs[j] })
	return out, nil
}

func (m *fakeMailbox) FetchUIDsWithUIDValidity(_ context.Context, _ store.MailAccount, _ string, uids []uint32, expected uint32, handle func(syncer.FetchedMessage) error) error {
	m.mu.Lock()
	if expected != m.uidValidity {
		m.mu.Unlock()
		return errors.New("uidvalidity changed")
	}
	var batch []syncer.FetchedMessage
	for _, uid := range uids {
		if msg, ok := m.messages[uid]; ok {
			batch = append(batch, msg)
		}
	}
	m.mu.Unlock()
	for _, msg := range batch {
		if err := handle(msg); err != nil {
			return err
		}
	}
	return nil
}

func (m *fakeMailbox) WatchMailbox(ctx context.Context, _ store.MailAccount, _ string, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}

type sentCopy struct {
	envelope   store.MailAccount
	recipients []string
	raw        []byte
}

// fakeSender stands in for the outgoing server. Queued errors answer the next
// sends in order; an empty queue accepts.
type fakeSender struct {
	mu        sync.Mutex
	sent      []sentCopy
	errs      []error
	verifyErr error
	verified  int
}

func (s *fakeSender) SendRaw(_ context.Context, account store.MailAccount, recipients []string, raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.errs) > 0 {
		err := s.errs[0]
		s.errs = s.errs[1:]
		if err != nil {
			return err
		}
	}
	s.sent = append(s.sent, sentCopy{envelope: account, recipients: recipients, raw: append([]byte(nil), raw...)})
	return nil
}

func (s *fakeSender) Verify(context.Context, store.MailAccount) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.verified++
	return 1, s.verifyErr
}

func (s *fakeSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent)
}

type apiHost struct {
	st     *store.Store
	userID int64
}

func (h *apiHost) Store() any                                 { return h.st }
func (h *apiHost) MasterKey() []byte                          { return testMasterKey }
func (h *apiHost) PluginEnabled(context.Context, string) bool { return true }
func (h *apiHost) RequireAPIAuth(http.ResponseWriter, *http.Request) (plugins.CurrentUser, bool) {
	return plugins.CurrentUser{UserID: h.userID}, h.userID > 0
}
func (h *apiHost) LoginUserID(http.ResponseWriter, *http.Request, int64) error { return nil }
func (h *apiHost) VerifyCSRF(http.ResponseWriter, *http.Request) bool          { return true }
func (h *apiHost) DecodeJSON(w http.ResponseWriter, r *http.Request, value any) bool {
	if err := json.NewDecoder(r.Body).Decode(value); err != nil {
		h.WriteAPIError(w, http.StatusBadRequest, "invalid JSON")
		return false
	}
	return true
}
func (*apiHost) WriteJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
func (*apiHost) WriteAPIError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
func (h *apiHost) ServerError(w http.ResponseWriter, err error) {
	h.WriteAPIError(w, http.StatusInternalServerError, err.Error())
}

type fixture struct {
	st      *store.Store
	owner   store.User
	other   store.User
	mailbox *fakeMailbox
	sender  *fakeSender
	backend *forwardRelayBackend
	host    *apiHost
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	owner, err := st.CreateUser(ctx, "owner@example.test", "Owner", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateUser(ctx, "other@example.test", "Other", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := st.UserDB(ctx, owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The migrations are read and split by the loader the server uses, so a
	// file it cannot split fails here rather than at the first deploy.
	manifests, err := plugins.LoadManifests(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	applied := 0
	for _, manifest := range manifests {
		if manifest.ID != pluginID {
			continue
		}
		for _, migration := range manifest.Migrations {
			for _, column := range migration.EnsureColumns {
				if _, err := db.ExecContext(ctx, column.DDL); err != nil {
					t.Fatalf("apply %s: %v", migration.ID, err)
				}
			}
			for _, stmt := range migration.Statements {
				if _, err := db.ExecContext(ctx, stmt); err != nil {
					t.Fatalf("apply %s: %v", migration.ID, err)
				}
			}
			applied++
		}
	}
	if applied == 0 {
		t.Fatal("forward relay migrations not found")
	}
	mailbox := newFakeMailbox(7)
	sender := &fakeSender{}
	return &fixture{st: st, owner: owner, other: other, mailbox: mailbox, sender: sender,
		backend: &forwardRelayBackend{source: mailbox, sender: sender},
		host:    &apiHost{st: st, userID: owner.ID}}
}

func (f *fixture) db(t *testing.T) *sql.DB {
	t.Helper()
	db, err := f.st.UserDB(context.Background(), f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func (f *fixture) call(t *testing.T, userID int64, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, "/api/"+path, reader)
	rec := httptest.NewRecorder()
	f.host.userID = userID
	f.backend.handleAPI(f.host, path, rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func ruleForm() map[string]any {
	return map[string]any{
		"name":         "DATEV Rechnungen",
		"imap":         map[string]any{"host": "w0123.kasserver.example", "username": "m0123", "password": "secret-imap"},
		"smtp":         map[string]any{"security": "tls"},
		"from_address": "rechnung-gw@different.example",
		"forward_to":   "upload@datev.example",
	}
}

func (f *fixture) createRule(t *testing.T) rule {
	t.Helper()
	code, out := f.call(t, f.owner.ID, http.MethodPost, "plugins/forward_relay/rules", ruleForm())
	if code != http.StatusOK {
		t.Fatalf("create rule: %d %v", code, out)
	}
	id := int64(out["rule"].(map[string]any)["id"].(float64))
	item, err := getRule(context.Background(), f.db(t), f.owner.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func (f *fixture) pass(t *testing.T, item rule) (bool, error) {
	t.Helper()
	fresh, err := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	return relayPass{db: f.db(t), source: f.mailbox, sender: f.sender, item: fresh, now: time.Now}.run(context.Background())
}

func (f *fixture) ledger(t *testing.T, item rule) []ledgerEntry {
	t.Helper()
	entries, err := recentLedger(context.Background(), f.db(t), item.UserID, item.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// refusal is the outgoing server answering code at stage, wrapped the way
// smtpclient wraps it.
func refusal(stage string, code int, msg string) error {
	return fmt.Errorf("%s: %w", stage, &textproto.Error{Code: code, Msg: msg})
}

func invoice(n int) string {
	return fmt.Sprintf("From: billing@vendor.example\r\nTo: rechnung@different.example\r\nSubject: Rechnung %d\r\nMessage-ID: <inv-%d@vendor.example>\r\n\r\nPDF %d\r\n", n, n, n)
}

func TestMailAlreadyInTheFolderIsNeverForwarded(t *testing.T) {
	f := newFixture(t)
	for i := 1; i <= 3; i++ {
		f.mailbox.deliver(invoice(i), time.Now().Add(-48*time.Hour))
	}
	item := f.createRule(t)
	if item.LastSourceUID != 3 || item.SourceUIDValidity != 7 {
		t.Fatalf("save did not start the rule at the end of the folder: uid=%d validity=%d", item.LastSourceUID, item.SourceUIDValidity)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 0 {
		t.Fatalf("forwarded %d messages that were in the folder before the rule existed", f.sender.count())
	}
	f.mailbox.deliver(invoice(4), time.Now())
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 1 {
		t.Fatalf("sent %d copies of one new message, want 1", f.sender.count())
	}
	sent := f.sender.sent[0]
	if sent.envelope.Email != "rechnung-gw@different.example" || sent.envelope.SMTPHost != "w0123.kasserver.example" ||
		sent.envelope.SMTPPort != 465 || sent.envelope.SMTPUsername != "m0123" || !sent.envelope.SMTPUseTLS {
		t.Fatalf("envelope = %+v, want the mailbox's own login on its own server", sent.envelope)
	}
	if len(sent.recipients) != 1 || sent.recipients[0] != "upload@datev.example" {
		t.Fatalf("recipients = %v", sent.recipients)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(sent.raw))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("From") != "rechnung-gw@different.example" || msg.Header.Get("Subject") != "Rechnung 4" {
		t.Fatalf("copy header From=%q Subject=%q", msg.Header.Get("From"), msg.Header.Get("Subject"))
	}
	entries := f.ledger(t, item)
	if len(entries) != 1 || entries[0].Status != statusSent || entries[0].Subject != "Rechnung 4" {
		t.Fatalf("ledger = %+v", entries)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.ForwardedTotal != 1 || fresh.LastSourceUID != 4 {
		t.Fatalf("rule counters: forwarded=%d position=%d", fresh.ForwardedTotal, fresh.LastSourceUID)
	}
}

func TestPassingRefusalHoldsThePositionUntilItSends(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.deliver(invoice(1), time.Now())
	f.mailbox.deliver(invoice(2), time.Now())
	f.sender.errs = []error{refusal("SMTP RCPT TO", 451, "4.3.0 try again later")}
	if _, err := f.pass(t, item); err == nil {
		t.Fatal("a passing refusal did not stop the pass")
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.LastSourceUID != 0 {
		t.Fatalf("position moved past a message still to be sent: %d", fresh.LastSourceUID)
	}
	if entries := f.ledger(t, item); len(entries) != 1 || entries[0].Status != statusRetrying || !strings.Contains(entries[0].Error, "451") {
		t.Fatalf("ledger = %+v", entries)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 2 {
		t.Fatalf("sent %d, want both messages once", f.sender.count())
	}
	fresh, _ = getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.LastSourceUID != 2 || fresh.ForwardedTotal != 2 {
		t.Fatalf("position=%d forwarded=%d", fresh.LastSourceUID, fresh.ForwardedTotal)
	}
}

func TestPermanentRefusalIsRecordedAndTheRuleMovesOn(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.deliver(invoice(1), time.Now())
	f.mailbox.deliver(invoice(2), time.Now())
	f.sender.errs = []error{refusal("finish SMTP message", 552, "5.3.4 Nachricht zu gro\xdf")} // as a server without UTF-8 says it
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 1 {
		t.Fatalf("sent %d, want the second message despite the first refusal", f.sender.count())
	}
	entries := f.ledger(t, item)
	byStatus := map[string]int{}
	for _, entry := range entries {
		byStatus[entry.Status]++
	}
	if byStatus[statusFailed] != 1 || byStatus[statusSent] != 1 {
		t.Fatalf("ledger = %+v", entries)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.LastSourceUID != 2 || fresh.FailedTotal != 1 {
		t.Fatalf("position=%d failed=%d", fresh.LastSourceUID, fresh.FailedTotal)
	}
}

func TestRetryingGivesUpAfterMaxAttempts(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.deliver(invoice(1), time.Now())
	for i := 0; i < maxAttempts; i++ {
		f.sender.errs = []error{refusal("SMTP DATA", 452, "4.2.2 mailbox full")}
		_, _ = f.pass(t, item)
	}
	entries := f.ledger(t, item)
	if len(entries) != 1 || entries[0].Status != statusFailed || entries[0].Attempts != maxAttempts {
		t.Fatalf("ledger = %+v", entries)
	}
	if !strings.Contains(entries[0].Error, "452") {
		t.Fatalf("error shown = %q", entries[0].Error)
	}
}

func TestOutgoingServerOutageCostsNoMail(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.deliver(invoice(1), time.Now())
	outages := []error{
		errors.New("connect to SMTP server: dial tcp: connection refused"),
		refusal("SMTP MAIL FROM", 421, "4.7.0 too many connections"),
		refusal("SMTP greeting", 554, "5.3.2 no service here"),
		refusal("SMTP hello", 451, "4.3.0 try later"),
		refusal("start SMTP TLS", 454, "4.7.0 TLS not available"),
		googletoken.AuthError{Err: &textproto.Error{Code: 454, Msg: "4.7.0 temporary authentication failure"}},
	}
	for i := 0; i < 3*maxAttempts; i++ {
		f.sender.errs = []error{outages[i%len(outages)]}
		if _, err := f.pass(t, item); err == nil {
			t.Fatal("an outage did not stop the pass")
		}
	}
	if entries := f.ledger(t, item); len(entries) != 0 {
		t.Fatalf("an outage was counted against the message: %+v", entries)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if entries := f.ledger(t, item); f.sender.count() != 1 || len(entries) != 1 || entries[0].Status != statusSent {
		t.Fatalf("sent=%d ledger=%+v, want the message sent once the server was back", f.sender.count(), entries)
	}
}

func TestPositionIsNotReadBackFromTheHighestUID(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.deliver(invoice(1), time.Now())
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	// The next searches name UID 1 again ("UID 2:*" answers the highest UID).
	// Its ledger row is pruned eventually; the position alone must keep it.
	if _, err := f.db(t).ExecContext(context.Background(), `DELETE FROM plugin_forward_relay_messages WHERE user_id = ?`, f.owner.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 1 {
		t.Fatalf("sent %d copies, want the message once", f.sender.count())
	}
}

func TestCredentialErrorsAreOnlyRefusals(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"imap refused":     {errors.New("login to IMAP server w0.example: NO [AUTHENTICATIONFAILED] invalid credentials"), true},
		"imap unavailable": {errors.New("login to IMAP server w0.example: NO [UNAVAILABLE] try again later"), false},
		"imap dropped":     {errors.New("login to IMAP server w0.example: EOF"), false},
		"smtp refused":     {googletoken.AuthError{Err: &textproto.Error{Code: 535, Msg: "5.7.8 bad credentials"}}, true},
		"smtp temporary":   {googletoken.AuthError{Err: &textproto.Error{Code: 454, Msg: "4.7.0 try later"}}, false},
		"smtp dropped":     {googletoken.AuthError{Err: errors.New("EOF")}, false},
		"not a login":      {errors.New("connect to SMTP server: connection refused"), false},
	}
	for name, tc := range cases {
		if got := isCredentialError(tc.err); got != tc.want {
			t.Errorf("%s: isCredentialError = %v, want %v", name, got, tc.want)
		}
	}
}

func TestStoredPasswordIsNotSentToANewServer(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	form := ruleForm()
	form["imap"] = map[string]any{"host": "w0123.kasserver.example", "username": "m0123"}
	form["smtp"] = map[string]any{"host": "smtp.elsewhere.example", "security": "tls"}
	path := fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID)
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusBadRequest {
		t.Fatalf("saved a new outgoing server with the stored password: %d %v", code, out)
	}
	form["imap"] = map[string]any{"host": "w0123.kasserver.example", "username": "m0123", "password": "secret-imap"}
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusOK {
		t.Fatalf("refused the new outgoing server with the password typed again: %d %v", code, out)
	}
	form["imap"] = map[string]any{"host": "w0123.kasserver.example", "username": "m0123"}
	form["name"] = "renamed"
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusOK {
		t.Fatalf("refused an edit that keeps the server the password already goes to: %d %v", code, out)
	}
}

func TestOwnCopyIsNotForwardedAgain(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	looped, _, _, err := relayedCopy([]byte(invoice(1)), item.FromAddress, item.RelayToken, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	f.mailbox.deliver(string(looped), time.Now())
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 0 {
		t.Fatal("the rule forwarded its own copy")
	}
	if entries := f.ledger(t, item); len(entries) != 1 || entries[0].Status != statusSkipped {
		t.Fatalf("ledger = %+v", entries)
	}
}

func TestRenumberedFolderIsNotForwardedAgain(t *testing.T) {
	f := newFixture(t)
	f.mailbox.deliver(invoice(1), time.Now().Add(-72*time.Hour))
	item := f.createRule(t)
	f.mailbox.deliver(invoice(2), time.Now())
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	f.mailbox.renumber(99)
	f.mailbox.deliver(invoice(3), time.Now())
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, sent := range f.sender.sent {
		msg, _ := mail.ReadMessage(bytes.NewReader(sent.raw))
		subjects = append(subjects, msg.Header.Get("Subject"))
	}
	if strings.Join(subjects, ",") != "Rechnung 2,Rechnung 3" {
		t.Fatalf("sent %v, want each new invoice exactly once and none of the old mail", subjects)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.SourceUIDValidity != 99 || fresh.LastSourceUID != 3 {
		t.Fatalf("rule after renumbering: validity=%d position=%d", fresh.SourceUIDValidity, fresh.LastSourceUID)
	}
}

func TestInterruptedRecoveryResumesAndKeepsRetrying(t *testing.T) {
	f := newFixture(t)
	f.mailbox.deliver(invoice(1), time.Now().Add(-72*time.Hour))
	item := f.createRule(t)
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	f.mailbox.renumber(99)
	f.mailbox.deliver(invoice(2), time.Now())
	f.mailbox.deliver(invoice(3), time.Now())
	// The renumbering is adopted, then the outgoing server answers 4xx for
	// the first message the recovery reaches.
	f.sender.errs = []error{refusal("SMTP RCPT TO", 451, "4.3.0 try again later")}
	if _, err := f.pass(t, item); err == nil {
		t.Fatal("a refusal during recovery did not stop the pass")
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.SourceUIDValidity != 99 || fresh.RecoverFrom.IsZero() {
		t.Fatalf("recovery not kept: validity=%d recover_from=%v", fresh.SourceUIDValidity, fresh.RecoverFrom)
	}
	if entries := f.ledger(t, item); len(entries) != 1 || entries[0].Status != statusRetrying {
		t.Fatalf("a passing refusal during recovery was final: %+v", entries)
	}
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	var subjects []string
	for _, sent := range f.sender.sent {
		msg, _ := mail.ReadMessage(bytes.NewReader(sent.raw))
		subjects = append(subjects, msg.Header.Get("Subject"))
	}
	if strings.Join(subjects, ",") != "Rechnung 2,Rechnung 3" {
		t.Fatalf("sent %v, want both invoices of the interrupted recovery and nothing older", subjects)
	}
	fresh, _ = getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if !fresh.RecoverFrom.IsZero() {
		t.Fatal("recovery was not cleared once everything was decided")
	}
}

func TestRecoveryNeverForwardsMailFromBeforeTheRule(t *testing.T) {
	f := newFixture(t)
	// In the folder an hour before the rule was saved: inside the recovery's
	// look back, but older than the rule.
	f.mailbox.deliver(invoice(1), time.Now().Add(-time.Hour))
	item := f.createRule(t)
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	f.mailbox.renumber(99)
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 0 {
		t.Fatal("the recovery forwarded mail that was in the folder before the rule")
	}
}

// The rule's start and a message's INTERNALDATE are both whole seconds, read
// off two different clocks. A message stamped with the very second the rule
// was saved counts as having arrived after it: of the two mistakes the
// boundary can make, sending on one message that was already there costs a
// duplicate upload, while skipping one that arrived after the save loses it.
func TestRecoveryForwardsMailFromTheSecondTheRuleStarted(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	item, _ = getRule(context.Background(), f.db(t), item.UserID, item.ID)
	// Delivered in the save's own second and renumbered before a pass saw it.
	f.mailbox.deliver(invoice(1), item.WatchStartedAt)
	f.mailbox.renumber(99)
	if _, err := f.pass(t, item); err != nil {
		t.Fatal(err)
	}
	if f.sender.count() != 1 {
		t.Fatalf("sent %d, want the message from the rule's first second forwarded once", f.sender.count())
	}
}

func TestSameSourceSpelledDifferentlyIsTheSameRule(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	form := ruleForm()
	form["imap"] = map[string]any{"host": "W0123.KasServer.example", "username": "m0123", "password": "secret-imap", "mailbox": "inbox"}
	form["forward_to"] = "upload@DATEV.example"
	if code, out := f.call(t, f.owner.ID, http.MethodPost, "plugins/forward_relay/rules", form); code != http.StatusConflict {
		t.Fatalf("a second rule for the same folder and recipient was created: %d %v", code, out)
	}
	// Renaming the folder to another spelling of INBOX keeps its position.
	f.mailbox.deliver(invoice(1), time.Now())
	form = ruleForm()
	form["imap"] = map[string]any{"host": "w0123.kasserver.example", "username": "m0123", "mailbox": "Inbox"}
	path := fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID)
	if code, out := f.call(t, f.owner.ID, http.MethodPut, path, form); code != http.StatusOK {
		t.Fatalf("edit: %d %v", code, out)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.Mailbox != "INBOX" || fresh.LastSourceUID != item.LastSourceUID {
		t.Fatalf("mailbox=%q position=%d, want INBOX at %d", fresh.Mailbox, fresh.LastSourceUID, item.LastSourceUID)
	}
}

func TestStaleSaveIsRefused(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	// Another window moved the rule to another folder after this save read it.
	moved := item
	moved.Mailbox = "Rechnungen"
	if _, err := updateRule(context.Background(), f.db(t), item, moved, true); err != nil {
		t.Fatal(err)
	}
	renamed := item
	renamed.Name = "renamed"
	if _, err := updateRule(context.Background(), f.db(t), item, renamed, false); !errors.Is(err, errRuleChanged) {
		t.Fatalf("stale save err = %v, want errRuleChanged", err)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.Mailbox != "Rechnungen" {
		t.Fatalf("the stale save wrote the old folder back: %q", fresh.Mailbox)
	}
}

func TestBaselineIsReadFromOneNumbering(t *testing.T) {
	f := newFixture(t)
	f.mailbox.deliver(invoice(1), time.Now())
	// The first answer named UIDVALIDITY 6 and no UIDNEXT; the folder the
	// fallback search reads is numbered 7.
	_, err := baselineUID(context.Background(), f.mailbox, store.MailAccount{}, "INBOX", imapclient.MailboxUIDSearch{UIDValidity: 6})
	if err == nil {
		t.Fatal("a baseline from another numbering was accepted")
	}
}

func TestRefusedLoginSwitchesTheRuleOff(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	f.mailbox.loginErr = errors.New("login to IMAP server w0123:993: Authentication failed.")
	worker := newRelayWorker(context.Background(), f.st, f.mailbox, f.sender, item)
	if _, err := worker.runOnce(); err == nil {
		t.Fatal("a refused login did not fail the pass")
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.Enabled || fresh.State != "needs_credentials" || !strings.Contains(fresh.LastError, "refused the login") {
		t.Fatalf("rule after refused login: enabled=%v state=%q error=%q", fresh.Enabled, fresh.State, fresh.LastError)
	}
}

func TestSaveTriesBothLoginsAndNeverReturnsPasswords(t *testing.T) {
	f := newFixture(t)
	f.mailbox.loginErr = errors.New("login to IMAP server x: Authentication failed.")
	code, out := f.call(t, f.owner.ID, http.MethodPost, "plugins/forward_relay/rules", ruleForm())
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "refused the login") ||
		!strings.Contains(fmt.Sprint(out["error"]), "The server answered: Authentication failed.") {
		t.Fatalf("bad IMAP login saved without the server's own answer: %d %v", code, out)
	}
	f.mailbox.loginErr = nil
	f.sender.verifyErr = &textproto.Error{Code: 535, Msg: "5.7.8 authentication failed"}
	code, out = f.call(t, f.owner.ID, http.MethodPost, "plugins/forward_relay/rules", ruleForm())
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "535") {
		t.Fatalf("bad SMTP login saved: %d %v", code, out)
	}
	f.sender.verifyErr = nil
	item := f.createRule(t)
	code, out = f.call(t, f.owner.ID, http.MethodGet, "plugins/forward_relay/rules", nil)
	if code != http.StatusOK {
		t.Fatal(code)
	}
	encoded, _ := json.Marshal(out)
	if strings.Contains(string(encoded), "secret-imap") || strings.Contains(string(encoded), item.EncryptedPassword) {
		t.Fatal("the rule list exposed the password")
	}

	// An edit that keeps the login keeps the password and the position.
	form := ruleForm()
	form["imap"] = map[string]any{"host": "w0123.kasserver.example", "username": "m0123"}
	form["forward_to"] = "upload@datev.example, buchhaltung@different.example"
	f.mailbox.deliver(invoice(1), time.Now())
	code, out = f.call(t, f.owner.ID, http.MethodPut, fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID), form)
	if code != http.StatusOK {
		t.Fatalf("edit without password: %d %v", code, out)
	}
	fresh, _ := getRule(context.Background(), f.db(t), item.UserID, item.ID)
	if fresh.EncryptedPassword != item.EncryptedPassword || fresh.LastSourceUID != item.LastSourceUID {
		t.Fatal("an edit that kept the login lost the password or the position")
	}
	if fresh.ForwardTo != "buchhaltung@different.example, upload@datev.example" {
		t.Fatalf("forward_to = %q", fresh.ForwardTo)
	}
	// Pointing the rule at another server needs that server's password: the
	// stored one is never sent somewhere new.
	form["imap"] = map[string]any{"host": "imap.elsewhere.example", "username": "m0123"}
	code, _ = f.call(t, f.owner.ID, http.MethodPut, fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID), form)
	if code != http.StatusBadRequest {
		t.Fatalf("moved the stored password to another server: %d", code)
	}
}

func TestRulesAreScopedToTheirOwner(t *testing.T) {
	f := newFixture(t)
	item := f.createRule(t)
	path := fmt.Sprintf("plugins/forward_relay/rules/%d", item.ID)
	code, out := f.call(t, f.other.ID, http.MethodGet, "plugins/forward_relay/rules", nil)
	if code != http.StatusOK || len(out["rules"].([]any)) != 0 {
		t.Fatalf("another user listed the rule: %d %v", code, out)
	}
	for _, attempt := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, path, ruleForm()},
		{http.MethodDelete, path, nil},
		{http.MethodPost, path + "/enabled", map[string]any{"enabled": false}},
		{http.MethodPost, path + "/run", map[string]any{}},
		{http.MethodGet, path + "/history", nil},
	} {
		if code, _ := f.call(t, f.other.ID, attempt.method, attempt.path, attempt.body); code != http.StatusNotFound {
			t.Fatalf("%s %s by another user = %d, want 404", attempt.method, attempt.path, code)
		}
	}
	fresh, err := getRule(context.Background(), f.db(t), f.owner.ID, item.ID)
	if err != nil || !fresh.Enabled {
		t.Fatalf("another user's requests changed the rule: %v enabled=%v", err, fresh.Enabled)
	}
	if _, err := getRule(context.Background(), f.db(t), f.other.ID, item.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("rule read under the other user's id: %v", err)
	}
}

func TestPreparedRuleRejectsUnsafeInput(t *testing.T) {
	cases := map[string]func(map[string]any){
		"plain IMAP to a remote host": func(m map[string]any) {
			m["imap"] = map[string]any{"host": "imap.example", "username": "u", "password": "p", "security": "plain"}
		},
		"sender with a display name in the address field": func(m map[string]any) { m["from_address"] = "Evil <gw@different.example>" },
		"newline in the sender name":                      func(m map[string]any) { m["from_name"] = "x\r\nBcc: victim@example" },
		"no recipient":                                    func(m map[string]any) { m["forward_to"] = "" },
		"465 as STARTTLS":                                 func(m map[string]any) { m["smtp"] = map[string]any{"security": "starttls", "port": 465} },
	}
	for name, mutate := range cases {
		form := ruleForm()
		mutate(form)
		encoded, _ := json.Marshal(form)
		var in ruleInput
		_ = json.Unmarshal(encoded, &in)
		if _, err := prepareRule(testMasterKey, 1, nil, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRecipientsAreOneSpellingWhateverTheOrder(t *testing.T) {
	prepared := func(forwardTo string) string {
		form := ruleForm()
		form["forward_to"] = forwardTo
		encoded, _ := json.Marshal(form)
		var in ruleInput
		_ = json.Unmarshal(encoded, &in)
		item, err := prepareRule(testMasterKey, 1, nil, in)
		if err != nil {
			t.Fatal(err)
		}
		return item.ForwardTo
	}
	// Local parts differing only in case may be two mailboxes; both stay, and
	// either order is the same rule.
	a := prepared("Upload@DATEV.example, upload@datev.example, upload@datev.example")
	b := prepared("upload@datev.example, Upload@datev.example")
	if a != b || a != "Upload@datev.example, upload@datev.example" {
		t.Fatalf("forward_to %q and %q, want both addresses once in one order", a, b)
	}
}

func TestInboxSpelledAnotherWayIsTheSameSource(t *testing.T) {
	stored := rule{IMAPHost: "w0123.kasserver.example", IMAPPort: 993, Username: "m0123", IMAPUseTLS: true, Mailbox: "inbox"}
	edited := stored
	edited.Mailbox = canonicalMailbox("Inbox")
	if sourceIdentityChanged(stored, edited) {
		t.Fatal("a rule stored as \"inbox\" lost its position on being saved as INBOX")
	}
	edited.Mailbox = "Rechnungen"
	if !sourceIdentityChanged(stored, edited) {
		t.Fatal("another folder was taken for the same source")
	}
}

func TestLongMessageIDsSharingAPrefixStayApart(t *testing.T) {
	prefix := "<" + strings.Repeat("x", maxMessageIDBytes)
	a, b := ledgerMessageID(prefix+"a@example>"), ledgerMessageID(prefix+"b@example>")
	if a == b || len(a) > maxMessageIDBytes {
		t.Fatalf("ids %q / %q: two messages compared equal or the stored id was not bounded", a, b)
	}
	if short := "<abc@example>"; ledgerMessageID(short) != short {
		t.Fatal("an ordinary Message-ID was not stored as written")
	}
}
