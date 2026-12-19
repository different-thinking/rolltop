// File overview: Watches each enabled rule's mailbox and forwards what arrives.
//
// The watched mailbox is read and never written: it is selected read-only, so
// nothing a rule does marks a message read, moves it or deletes it. What a rule
// has decided lives in its own ledger and in its position (the highest UID
// below which everything is decided), never in the mailbox.

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/textproto"
	"sort"
	"strings"
	"sync"
	"time"

	"rolltop/backend/googletoken"
	"rolltop/backend/imapclient"
	"rolltop/backend/mailparse"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

const (
	reconcileInterval = 30 * time.Second
	// pollInterval is the fallback for a server without IDLE and for an IDLE
	// session that missed something; IDLE is what makes forwarding prompt.
	pollInterval = 5 * time.Minute
	// maxPerPass bounds one pass, so a burst is worked off in steps that each
	// record their progress instead of one pass that holds everything.
	maxPerPass = 50
	// maxAttempts is how often a message the outgoing server refused for a
	// passing reason is tried before the rule gives up on it and moves on. A
	// rule that stopped at one message forever would forward nothing again;
	// with the backoff between passes, twelve attempts span about three hours.
	maxAttempts = 12
	// maxRelayBytes refuses a copy no outgoing server would accept anyway.
	maxRelayBytes   = 50 << 20
	maxRetryDelay   = 30 * time.Minute
	ledgerRetention = 180 * 24 * time.Hour
	// recoveryLookback reaches back past the last check after a renumbering,
	// because SEARCH SINCE counts whole days in the server's zone.
	recoveryLookback = 24 * time.Hour
	// sentRecordAttempts is how often an accepted send's ledger row is
	// written before the pass gives up on it.
	sentRecordAttempts = 5
)

// mailboxSource is the IMAP side a rule needs; *imapclient.Fetcher provides it.
type mailboxSource interface {
	SearchMailboxUIDsSince(ctx context.Context, account store.MailAccount, mailbox string, afterUID uint32, since time.Time) (imapclient.MailboxUIDSearch, error)
	FetchUIDsWithUIDValidity(ctx context.Context, account store.MailAccount, mailbox string, uids []uint32, expectedUIDValidity uint32, handle func(syncer.FetchedMessage) error) error
	WatchMailbox(ctx context.Context, account store.MailAccount, mailbox string, onChange func()) error
}

// relaySender is the SMTP side; *smtpclient.Sender provides it.
type relaySender interface {
	SendRaw(ctx context.Context, account store.MailAccount, recipients []string, raw []byte) error
	Verify(ctx context.Context, account store.MailAccount) (int64, error)
}

type workerKey struct {
	userID int64
	ruleID int64
}

type relayManager struct {
	store  *store.Store
	source mailboxSource
	sender relaySender
	// notices mails the reader about failures; nil on a host that cannot.
	notices noticeSender

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	lifecycleMu sync.Mutex
	mu          sync.Mutex
	workers     map[workerKey]*relayWorker
	pending     map[workerKey]bool
	wg          sync.WaitGroup
}

func newRelayManager(base context.Context, st *store.Store, source mailboxSource, sender relaySender) *relayManager {
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	return &relayManager{store: st, source: source, sender: sender, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), workers: make(map[workerKey]*relayWorker),
		pending: make(map[workerKey]bool)}
}

func (m *relayManager) Start() {
	if m.notices != nil {
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.noticeLoop()
		}()
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		ticker := time.NewTicker(reconcileInterval)
		defer ticker.Stop()
		for {
			if err := m.reconcile(); err != nil && !errors.Is(err, context.Canceled) {
				log.Printf("forward relay reconciliation: %v", err)
			}
			select {
			case <-m.ctx.Done():
				return
			case <-m.wake:
			case <-ticker.C:
			}
		}
	}()
}

func (m *relayManager) Stop() {
	m.cancel()
	m.lifecycleMu.Lock()
	m.mu.Lock()
	workers := make([]*relayWorker, 0, len(m.workers))
	for _, worker := range m.workers {
		workers = append(workers, worker)
	}
	m.workers = make(map[workerKey]*relayWorker)
	m.mu.Unlock()
	for _, worker := range workers {
		worker.Stop()
	}
	m.lifecycleMu.Unlock()
	m.wg.Wait()
}

func (m *relayManager) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Trigger asks a rule's worker for a pass now, or queues the request for the
// worker the next reconciliation starts.
func (m *relayManager) Trigger(userID, ruleID int64) {
	key := workerKey{userID: userID, ruleID: ruleID}
	m.mu.Lock()
	worker := m.workers[key]
	if worker == nil {
		m.pending[key] = true
	}
	m.mu.Unlock()
	if worker != nil {
		worker.Trigger()
		return
	}
	m.Wake()
}

// MutateRule stops the rule's worker before its row changes, so an edit, a
// pause or a delete never races a send that still uses the old settings.
func (m *relayManager) MutateRule(userID, ruleID int64, mutate func() error) error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	key := workerKey{userID: userID, ruleID: ruleID}
	m.mu.Lock()
	worker := m.workers[key]
	delete(m.workers, key)
	delete(m.pending, key)
	m.mu.Unlock()
	if worker != nil {
		worker.Stop()
	}
	err := mutate()
	m.Wake()
	return err
}

func (m *relayManager) reconcile() error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	users, err := m.store.ListUsers(m.ctx)
	if err != nil {
		return err
	}
	desired := make(map[workerKey]rule)
	for _, user := range users {
		db, err := m.store.UserDB(m.ctx, user.ID)
		if err != nil {
			continue
		}
		items, err := listRules(m.ctx, db, user.ID, true)
		if err != nil {
			continue
		}
		for _, item := range items {
			desired[workerKey{userID: user.ID, ruleID: item.ID}] = item
		}
	}
	var stop, start []*relayWorker
	m.mu.Lock()
	for key, worker := range m.workers {
		if item, ok := desired[key]; !ok || !worker.sameVersion(item) {
			delete(m.workers, key)
			stop = append(stop, worker)
		}
	}
	for key, item := range desired {
		if m.workers[key] == nil {
			worker := newRelayWorker(m.ctx, m.store, m.source, m.sender, item)
			m.workers[key] = worker
			start = append(start, worker)
		}
	}
	pending := m.pending
	m.pending = make(map[workerKey]bool)
	m.mu.Unlock()
	for _, worker := range stop {
		worker.Stop()
	}
	for _, worker := range start {
		worker.Start()
	}
	for key := range pending {
		m.mu.Lock()
		worker := m.workers[key]
		m.mu.Unlock()
		if worker != nil {
			worker.Trigger()
		}
	}
	return nil
}

type relayWorker struct {
	store  *store.Store
	source mailboxSource
	sender relaySender
	item   rule

	ctx      context.Context
	cancel   context.CancelFunc
	triggers chan struct{}
	wg       sync.WaitGroup
	stopOnce sync.Once
	now      func() time.Time
}

func newRelayWorker(parent context.Context, st *store.Store, source mailboxSource, sender relaySender, item rule) *relayWorker {
	ctx, cancel := context.WithCancel(parent)
	return &relayWorker{store: st, source: source, sender: sender, item: item,
		ctx: ctx, cancel: cancel, triggers: make(chan struct{}, 1), now: time.Now}
}

// sameVersion reports whether a running worker still matches its row. Every
// field a pass reads from the worker's copy is compared, so an edit restarts it.
func (w *relayWorker) sameVersion(item rule) bool {
	a := w.item
	return a.Enabled == item.Enabled && a.IMAPHost == item.IMAPHost && a.IMAPPort == item.IMAPPort &&
		a.IMAPUseTLS == item.IMAPUseTLS && a.Username == item.Username &&
		a.EncryptedPassword == item.EncryptedPassword && a.Mailbox == item.Mailbox
}

func (w *relayWorker) Start() {
	w.wg.Add(2)
	go func() {
		defer w.wg.Done()
		w.runLoop()
	}()
	go func() {
		defer w.wg.Done()
		w.idleLoop()
	}()
	w.Trigger()
}

func (w *relayWorker) Stop() {
	w.stopOnce.Do(w.cancel)
	w.wg.Wait()
}

func (w *relayWorker) Trigger() {
	select {
	case w.triggers <- struct{}{}:
	default:
	}
}

func (w *relayWorker) runLoop() {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-w.triggers:
		case <-ticker.C:
		}
		more, err := w.runOnce()
		if err == nil {
			failures = 0
			if more {
				w.Trigger()
			}
			continue
		}
		if errors.Is(err, context.Canceled) || w.ctx.Err() != nil {
			return
		}
		failures++
		select {
		case <-w.ctx.Done():
			return
		case <-time.After(retryDelay(failures)):
			w.Trigger()
		}
	}
}

func (w *relayWorker) idleLoop() {
	failures := 0
	for {
		if w.ctx.Err() != nil {
			return
		}
		err := w.source.WatchMailbox(w.ctx, imapAccount(w.item), w.item.Mailbox, w.Trigger)
		if errors.Is(err, context.Canceled) || w.ctx.Err() != nil {
			return
		}
		// A server without IDLE refuses every attempt; the poll still covers
		// it, so this only backs off and never reports the rule as broken.
		failures++
		if failures == 1 || failures%10 == 0 {
			log.Printf("forward relay idle user_id=%d rule_id=%d: %s", w.item.UserID, w.item.ID, describeIMAPError(err))
		}
		select {
		case <-w.ctx.Done():
			return
		case <-time.After(retryDelay(failures)):
		}
	}
}

// runOnce works off what arrived since the rule's position. It reports more
// when it stopped at maxPerPass with mail still waiting.
func (w *relayWorker) runOnce() (more bool, err error) {
	db, err := w.store.UserDB(w.ctx, w.item.UserID)
	if err != nil {
		return false, err
	}
	item, err := getRule(w.ctx, db, w.item.UserID, w.item.ID)
	if err != nil || !item.Enabled {
		return false, err
	}
	pass := relayPass{db: db, source: w.source, sender: w.sender, item: item, now: w.now}
	more, err = pass.run(w.ctx)
	if err == nil {
		_ = setRuleState(context.Background(), db, item, "watching", "", w.now(), time.Time{}, w.now())
		_ = pruneLedger(context.Background(), db, item, w.now())
		return more, nil
	}
	if errors.Is(err, context.Canceled) || w.ctx.Err() != nil {
		return false, err
	}
	message := describeError(err)
	if isCredentialError(err) {
		if suspendRule(context.Background(), db, item, message) == nil {
			// Disabled now; the manager drops the worker on its next pass,
			// and stopping here keeps the IDLE loop from logging in again first.
			w.stopOnce.Do(w.cancel)
			return false, err
		}
	}
	_ = setRuleState(context.Background(), db, item, "retrying", message, time.Time{}, w.now().Add(retryDelay(1)), w.now())
	return false, err
}

// relayPass is one pass over one rule's mailbox. It is separate from the
// worker so that a test can drive it without goroutines.
type relayPass struct {
	db     *sql.DB
	source mailboxSource
	sender relaySender
	item   rule
	now    func() time.Time
}

func (p relayPass) run(ctx context.Context) (bool, error) {
	item := p.item
	source := imapAccount(item)
	search, err := p.source.SearchMailboxUIDsSince(ctx, source, item.Mailbox, item.LastSourceUID, time.Time{})
	if err != nil {
		return false, err
	}
	if search.UIDValidity == 0 {
		return false, errors.New("the mail server did not report the folder's UIDVALIDITY")
	}
	if item.SourceUIDValidity == 0 || item.SourceUIDValidity != search.UIDValidity {
		// The folder was renumbered (or the rule never saw it, which the save
		// prevents). The old position counts UIDs that no longer exist, so the
		// rule restarts at the current end of the folder -- never at its start,
		// which would forward the whole folder -- and looks back only as far as
		// the last time it checked, recognising what it decided by Message-ID.
		baseline, err := baselineUID(ctx, p.source, source, item.Mailbox, search)
		if err != nil {
			return false, err
		}
		var recoverFrom time.Time
		if item.SourceUIDValidity != 0 && !item.LastCheckedAt.IsZero() {
			recoverFrom = item.LastCheckedAt
		}
		if err := adoptGeneration(ctx, p.db, item, search.UIDValidity, baseline, recoverFrom); err != nil {
			return false, err
		}
		log.Printf("forward relay user_id=%d rule_id=%d: folder generation changed, restarting at uid=%d", item.UserID, item.ID, baseline)
		item.SourceUIDValidity = search.UIDValidity
		item.LastSourceUID = baseline
		item.RecoverFrom = recoverFrom
		item.RecoverUntilUID = baseline
		if recoverFrom.IsZero() {
			return true, nil
		}
	}
	if !item.RecoverFrom.IsZero() {
		return p.recover(ctx, item)
	}
	uids := make([]uint32, 0, len(search.UIDs))
	for _, uid := range search.UIDs {
		// "UID n:*" names the highest UID in the folder when nothing is above
		// n, because "*" is that UID. Outside recovery nothing at or below the
		// position is ever a candidate: it is decided, or it was in the folder
		// before the rule began.
		if uid > item.LastSourceUID {
			uids = append(uids, uid)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	decided, attempts, err := decidedUIDs(ctx, p.db, item, search.UIDValidity, uids)
	if err != nil {
		return false, err
	}
	var todo []uint32
	for _, uid := range uids {
		if !decided[uid] {
			todo = append(todo, uid)
		}
	}
	more := len(todo) > maxPerPass
	if more {
		todo = todo[:maxPerPass]
	}
	if len(todo) > 0 {
		recipients := recipientList(item.ForwardTo)
		from := formatFrom(item.FromName, item.FromAddress)
		envelope := smtpAccount(item)
		fetched := make(map[uint32]bool, len(todo))
		err = p.source.FetchUIDsWithUIDValidity(ctx, source, item.Mailbox, todo, search.UIDValidity, func(message syncer.FetchedMessage) error {
			fetched[message.UID] = true
			return p.relayOne(ctx, item, message, search.UIDValidity, from, envelope, recipients, attempts[message.UID], false)
		})
		if err != nil {
			return false, err
		}
		decided, _, err = decidedUIDs(ctx, p.db, item, search.UIDValidity, uids)
		if err != nil {
			return false, err
		}
		// A UID the fetch did not return was expunged between the search and
		// the fetch. There is nothing left to forward, so the position may
		// move past it.
		for _, uid := range todo {
			if !fetched[uid] {
				decided[uid] = true
			}
		}
	}
	// The position moves over the decided prefix only: a message still being
	// retried holds it, so nothing behind it is ever skipped on the way.
	position := uint32(0)
	for _, uid := range uids {
		if !decided[uid] {
			break
		}
		position = uid
	}
	if position > item.LastSourceUID {
		if err := advancePosition(ctx, p.db, item, search.UIDValidity, position); err != nil {
			return false, err
		}
	}
	return more, nil
}

// recover works off what a renumbering left to look at again: the messages
// at or below the position the new numbering started at that arrived since the
// rule last checked under the old one. It runs before anything newer, and the
// recovery is cleared only once every one of them is decided, so a pass that
// fails part way -- a lost connection, a server answering 4xx, a restart --
// picks up where it stopped instead of leaving the rest behind.
func (p relayPass) recover(ctx context.Context, item rule) (bool, error) {
	source := imapAccount(item)
	// SEARCH SINCE counts whole days, in the server's zone.
	since := item.RecoverFrom.Add(-recoveryLookback)
	if !item.WatchStartedAt.IsZero() && since.Before(item.WatchStartedAt) {
		since = item.WatchStartedAt
	}
	search, err := p.source.SearchMailboxUIDsSince(ctx, source, item.Mailbox, 0, since)
	if err != nil {
		return false, err
	}
	if search.UIDValidity != item.SourceUIDValidity {
		// Renumbered again; the next pass adopts the new numbering.
		return true, nil
	}
	uids := make([]uint32, 0, len(search.UIDs))
	for _, uid := range search.UIDs {
		if uid <= item.RecoverUntilUID {
			uids = append(uids, uid)
		}
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	decided, attempts, err := decidedUIDs(ctx, p.db, item, search.UIDValidity, uids)
	if err != nil {
		return false, err
	}
	var todo []uint32
	for _, uid := range uids {
		if !decided[uid] {
			todo = append(todo, uid)
		}
	}
	if len(todo) > 0 {
		recipients := recipientList(item.ForwardTo)
		from := formatFrom(item.FromName, item.FromAddress)
		envelope := smtpAccount(item)
		// relayOne returns an error for every outcome that leaves a message
		// undecided, so a fetch that completes has decided all of them (or
		// found them expunged).
		err = p.source.FetchUIDsWithUIDValidity(ctx, source, item.Mailbox, todo, search.UIDValidity, func(message syncer.FetchedMessage) error {
			return p.relayOne(ctx, item, message, search.UIDValidity, from, envelope, recipients, attempts[message.UID], true)
		})
		if err != nil {
			return false, err
		}
	}
	if err := finishRecovery(ctx, p.db, item, search.UIDValidity); err != nil {
		return false, err
	}
	return true, nil
}

// relayOne sends one message on and records what happened. It returns an
// error only for what should stop the pass: a refused login, a lost
// connection, or a database that cannot record the outcome. A refusal that
// concerns this message alone is recorded against it and the pass goes on.
func (p relayPass) relayOne(ctx context.Context, item rule, message syncer.FetchedMessage, uidValidity uint32, from string, envelope store.MailAccount, recipients []string, priorAttempts int, recovering bool) error {
	size := int64(len(message.Raw))
	if size > maxRelayBytes {
		return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summarizeMessage(message.Raw), size, statusFailed,
			fmt.Sprintf("The message is %d MB, larger than the %d MB a forward may carry.", size>>20, maxRelayBytes>>20))
	}
	relayed, summary, skip, err := relayedCopy(message.Raw, from, item.RelayToken, p.now())
	if err != nil {
		return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summary, size, statusFailed,
			"The message could not be read: "+err.Error())
	}
	if skip != "" {
		return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summary, size, statusSkipped, skip)
	}
	if recovering {
		// Both stamps are whole seconds from two clocks; a message from the
		// save's own second is taken as arriving after it, because skipping
		// one that did loses it.
		if !message.InternalDate.IsZero() && !item.WatchStartedAt.IsZero() && message.InternalDate.Before(item.WatchStartedAt) {
			return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summary, size, statusSkipped,
				"It was in the folder before the rule began watching it.")
		}
		known, err := decidedMessageID(ctx, p.db, item, summary.MessageID)
		if err != nil {
			return err
		}
		if known {
			return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summary, size, statusSkipped,
				"Already handled before the folder was renumbered.")
		}
		arrivedBefore := !message.InternalDate.IsZero() && message.InternalDate.Before(item.RecoverFrom)
		if summary.MessageID == "" && arrivedBefore {
			return recordOutcome(ctx, p.db, item, uidValidity, message.UID, summary, size, statusSkipped,
				"The folder was renumbered and this message has no Message-ID, so it cannot be told apart from one already forwarded. Not sent again.")
		}
	}
	sendErr := p.sender.SendRaw(ctx, envelope, recipients, relayed)
	// From here on the outcome is recorded even when the pass is being
	// stopped: a send the server accepted and the ledger never heard of is
	// sent a second time by the next pass.
	recordCtx := context.WithoutCancel(ctx)
	if sendErr == nil {
		return recordSent(recordCtx, p.db, item, uidValidity, message.UID, summary, size)
	}
	if errors.Is(sendErr, context.Canceled) || ctx.Err() != nil {
		return sendErr
	}
	// Only the server's answer to this message counts against it. A login
	// problem, a connection that could not be made or was lost, and a 421
	// (the server closing the session) say nothing about the message: they
	// stop the pass, the message keeps the rule's position, and an outage of
	// any length costs no mail.
	code, answered := messageReplyCode(sendErr)
	if !answered || code == 421 {
		return sendErr
	}
	status := statusRetrying
	if code >= 500 || priorAttempts+1 >= maxAttempts {
		status = statusFailed
	}
	if err := recordOutcome(recordCtx, p.db, item, uidValidity, message.UID, summary, size, status, describeError(sendErr)); err != nil {
		return err
	}
	if status == statusRetrying {
		// The server is having a moment; the messages behind this one would
		// meet the same answer. Stop and let the backoff try again.
		return sendErr
	}
	return nil
}

// recordSent records a send the server accepted. That row is the only thing
// that keeps the next pass from sending the message again, so a database that
// fails to take it is asked again, for a while, before the pass gives up.
func recordSent(ctx context.Context, db *sql.DB, item rule, uidValidity, uid uint32, summary sourceSummary, size int64) error {
	var err error
	for attempt := 0; attempt < sentRecordAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		if err = recordOutcome(ctx, db, item, uidValidity, uid, summary, size, statusSent, ""); err == nil {
			return nil
		}
		log.Printf("forward relay user_id=%d rule_id=%d: recording sent uid=%d failed (attempt %d): %v", item.UserID, item.ID, uid, attempt+1, err)
	}
	return err
}

// baselineUID is the last UID in the folder: the rule forwards what arrives
// after it. UIDNEXT answers that without a search on every server that sends
// it; one that does not is asked for its UIDs.
func baselineUID(ctx context.Context, source mailboxSource, account store.MailAccount, mailbox string, search imapclient.MailboxUIDSearch) (uint32, error) {
	if search.UIDNext > 0 {
		return search.UIDNext - 1, nil
	}
	all, err := source.SearchMailboxUIDsSince(ctx, account, mailbox, 0, time.Time{})
	if err != nil {
		return 0, err
	}
	if all.UIDValidity != search.UIDValidity {
		// The highest UID of another numbering says nothing about this one.
		return 0, errors.New("the folder was renumbered while it was being read; try again")
	}
	var highest uint32
	for _, uid := range all.UIDs {
		highest = max(highest, uid)
	}
	return highest, nil
}

func imapAccount(item rule) store.MailAccount {
	return store.MailAccount{
		ID: item.ID, UserID: item.UserID, Host: item.IMAPHost, Port: item.IMAPPort,
		Username: item.Username, EncryptedPassword: item.EncryptedPassword, UseTLS: item.IMAPUseTLS,
		AuthType: store.AuthTypePassword,
	}
}

// smtpAccount is the envelope a rule sends with. The envelope sender is the
// configured From address, so the copy aligns with the domain it claims and a
// bounce returns to an address the reader owns rather than to the watched box.
func smtpAccount(item rule) store.MailAccount {
	username, password := item.Username, item.EncryptedPassword
	if strings.TrimSpace(item.SMTPUsername) != "" {
		username, password = item.SMTPUsername, item.EncryptedSMTPPassword
	}
	return store.MailAccount{
		UserID: item.UserID, Email: item.FromAddress, SMTPHost: item.SMTPHost, SMTPPort: item.SMTPPort,
		SMTPUsername: username, EncryptedSMTPPassword: password, SMTPUseTLS: item.SMTPUseTLS,
		AuthType: store.AuthTypePassword,
	}
}

// recipientList splits a rule's stored recipients for the SMTP envelope.
func recipientList(value string) []string {
	var out []string
	for _, part := range strings.Split(value, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, fromAddressOnly(part))
		}
	}
	return out
}

func retryDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	delay := 15 * time.Second
	for i := 1; i < failures && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	return min(delay, maxRetryDelay)
}

// smtpReplyCode is the outgoing server's reply code when err is the server
// answering, and false when the error is the connection's: a dial, a TLS
// handshake, a timeout or a dropped session.
func smtpReplyCode(err error) (int, bool) {
	var protocol *textproto.Error
	if errors.As(err, &protocol) && protocol.Code >= 400 && protocol.Code < 600 {
		return protocol.Code, true
	}
	return 0, false
}

// messageReplyCode is the outgoing server's answer to this message: a reply
// to MAIL FROM, RCPT TO or DATA, or to the message's content. A greeting, an
// EHLO, a STARTTLS or a login the server refuses happens before the message
// is named at all and says nothing about it -- the next message would meet the
// same refusal -- so those count as the server's state, like an outage.
func messageReplyCode(err error) (int, bool) {
	code, answered := smtpReplyCode(err)
	if !answered {
		return 0, false
	}
	var auth googletoken.AuthError
	if errors.As(err, &auth) {
		return 0, false
	}
	message := err.Error()
	for _, stage := range []string{"SMTP MAIL FROM:", "SMTP RCPT TO:", "SMTP DATA:", "finish SMTP message:"} {
		if strings.Contains(message, stage) {
			return code, true
		}
	}
	return 0, false
}

// isCredentialError reports a login the server refused for good, on either
// side -- the case that switches a rule off until the reader saves the right
// password. A server that says it cannot check the login right now (SMTP 4xx,
// IMAP [UNAVAILABLE]) or a connection lost during the login is not that case
// and is retried like any other passing failure.
func isCredentialError(err error) bool {
	var auth googletoken.AuthError
	if errors.As(err, &auth) {
		code, answered := smtpReplyCode(err)
		return answered && code >= 500
	}
	message := strings.ToLower(err.Error())
	if !strings.Contains(message, "login to imap server") {
		return false
	}
	for _, passing := range []string{"unavailable", "temporar", "try again", "timeout", "deadline", "eof", "connection reset", "broken pipe", "closed"} {
		if strings.Contains(message, passing) {
			return false
		}
	}
	return true
}

// describeError is what the reader sees about a failure. SMTP refusals are
// shown with the server's own words, which name the reason; IMAP failures are
// reduced to their kind, because their text can name internal addresses.
func describeError(err error) string {
	if err == nil {
		return ""
	}
	var auth googletoken.AuthError
	if errors.As(err, &auth) {
		return "The outgoing server refused the login: " + truncate(auth.Error(), 300)
	}
	var protocol *textproto.Error
	if errors.As(err, &protocol) {
		return truncate(fmt.Sprintf("The outgoing server answered %d %s", protocol.Code, protocol.Msg), 500)
	}
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "smtp") {
		switch {
		case strings.Contains(message, "timeout"), strings.Contains(message, "deadline"):
			return "The outgoing server timed out."
		case strings.Contains(message, "no such host"), strings.Contains(message, "connection refused"), strings.Contains(message, "connect to smtp"):
			return "The outgoing server could not be reached."
		case strings.Contains(message, "tls"), strings.Contains(message, "certificate"):
			return "The outgoing server's TLS connection could not be established."
		default:
			return "The outgoing server did not accept the message."
		}
	}
	return describeIMAPError(err)
}

// imapLoginReply is what the server said when it refused a login, read off
// the error the client wraps it in ("login to IMAP server host:993: <reply>").
// It is the one clue to *why* -- a wrong password, a locked mailbox, a host the
// mailbox does not live on, an address blocked after too many attempts -- and
// it never carries the password, which goes to the server and not back.
func imapLoginReply(message string) string {
	const marker = "login to IMAP server "
	i := strings.Index(message, marker)
	if i < 0 {
		return ""
	}
	rest := message[i+len(marker):]
	j := strings.Index(rest, ": ")
	if j < 0 {
		return ""
	}
	return truncate(strings.Join(strings.Fields(mailparse.SanitizeText(rest[j+2:])), " "), 200)
}

func describeIMAPError(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ToLower(err.Error())
	switch {
	case strings.Contains(message, "login to imap server"):
		described := "The mail server refused the login. Check the username and password."
		if reply := imapLoginReply(err.Error()); reply != "" {
			described += " The server answered: " + reply
		}
		return described
	case errors.Is(err, context.DeadlineExceeded), strings.Contains(message, "timeout"), strings.Contains(message, "deadline"):
		return "The mail server timed out."
	case strings.Contains(message, "certificate"), strings.Contains(message, "tls"):
		return "The mail server's TLS connection could not be verified."
	case strings.Contains(message, "no such host"), strings.Contains(message, "connection refused"):
		return "The mail server could not be reached."
	case strings.Contains(message, "select mailbox"):
		return "The folder could not be opened. Check its name."
	case strings.Contains(message, "uidvalidity"):
		return "The folder changed while it was being read. It will be read again."
	default:
		return "The mail server could not complete the request."
	}
}
