// File overview: Per-routine reconciliation, IDLE watching, and copy-only IMAP transfer engine.

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"rolltop/backend/imapclient"
	"rolltop/backend/plugins"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

const (
	reconcileInterval     = 30 * time.Second
	pollInterval          = 15 * time.Minute
	runProgressWriteEvery = 25
	remoteSyncChunkSize   = 25
	remoteSyncChunkYield  = 500 * time.Millisecond
	// One message may legitimately take long to upload, but a destination that
	// stops answering must not hold the routine forever.
	remoteSyncAppendTimeout               = 5 * time.Minute
	mailboxGenerationRecoveryPollInterval = 2 * time.Second
	remoteSyncForegroundAcquireTimeout    = 90 * time.Second
)

var errRemoteSyncDeferredForRecovery = errors.New("remote IMAP sync deferred for mailbox recovery")
var errRemoteSyncCoordinatorTimeout = errors.New("local mailbox work did not yield for remote IMAP sync")

type workerKey struct {
	userID    int64
	routineID int64
}

type routineManager struct {
	host    plugins.BackendStartHost
	store   *store.Store
	fetcher *imapclient.Fetcher

	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}

	lifecycleMu sync.Mutex
	mu          sync.Mutex
	workers     map[workerKey]*routineWorker
	pending     map[workerKey]string
	wg          sync.WaitGroup
}

func newRoutineManager(host plugins.BackendStartHost, st *store.Store, fetcher *imapclient.Fetcher) *routineManager {
	// Derive from the host's process lifetime when it offers one, so a server
	// shutdown interrupts routine workers before the database closes under
	// them; Stop() still cancels explicitly for plugin disable/reload.
	base := context.Background()
	if lifecycle, ok := host.(plugins.LifecycleHost); ok {
		if lifetime := lifecycle.Lifetime(); lifetime != nil {
			base = lifetime
		}
	}
	ctx, cancel := context.WithCancel(base)
	return &routineManager{
		host: host, store: st, fetcher: fetcher, ctx: ctx, cancel: cancel,
		wake: make(chan struct{}, 1), workers: make(map[workerKey]*routineWorker),
		pending: make(map[workerKey]string),
	}
}

func (m *routineManager) Start() {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.recoverInterruptedRuns()
		m.reconcileLoop()
	}()
	if m.ctx.Err() == nil {
		m.Wake()
	}
}

func (m *routineManager) recoverInterruptedRuns() {
	users, err := m.store.ListUsers(m.ctx)
	if err != nil {
		if m.ctx.Err() == nil {
			log.Printf("remote imap sync startup recovery: %v", err)
		}
		return
	}
	for _, user := range users {
		if m.ctx.Err() != nil {
			return
		}
		db, err := m.store.UserDB(m.ctx, user.ID)
		if err != nil {
			continue
		}
		interrupted, err := recoverInterruptedRuns(m.ctx, db, user.ID)
		if err != nil {
			log.Printf("remote imap sync startup recovery user_id=%d: %v", user.ID, err)
			continue
		}
		if interrupted > 0 {
			log.Printf("remote imap sync startup recovery user_id=%d interrupted_runs=%d", user.ID, interrupted)
		}
	}
}

func (m *routineManager) Stop() {
	m.cancel()
	m.lifecycleMu.Lock()
	m.mu.Lock()
	workers := make([]*routineWorker, 0, len(m.workers))
	for _, worker := range m.workers {
		workers = append(workers, worker)
	}
	m.workers = make(map[workerKey]*routineWorker)
	m.mu.Unlock()
	for _, worker := range workers {
		worker.Stop()
	}
	m.lifecycleMu.Unlock()
	m.wg.Wait()
}

// MutateRoutine stops any active copy before changing its persisted settings.
// This prevents an edit, pause, or delete from racing a remote APPEND that still
// uses the prior source or destination configuration.
func (m *routineManager) MutateRoutine(userID, routineID int64, mutate func() error) error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()

	key := workerKey{userID: userID, routineID: routineID}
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

func (m *routineManager) Wake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *routineManager) Trigger(userID, routineID int64, trigger string) bool {
	key := workerKey{userID: userID, routineID: routineID}
	m.mu.Lock()
	worker := m.workers[key]
	if worker == nil {
		m.pending[key] = trigger
	}
	m.mu.Unlock()
	if worker != nil {
		worker.Trigger(trigger)
		return true
	}
	m.Wake()
	return false
}

func (m *routineManager) reconcileLoop() {
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for {
		if err := m.reconcile(); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("remote imap sync reconciliation: %v", err)
		}
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		case <-ticker.C:
		}
	}
}

func (m *routineManager) reconcile() error {
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if err := m.ctx.Err(); err != nil {
		return err
	}
	users, err := m.store.ListUsers(m.ctx)
	if err != nil {
		return err
	}
	desired := make(map[workerKey]routine)
	for _, user := range users {
		if m.ctx.Err() != nil {
			return m.ctx.Err()
		}
		db, err := m.store.UserDB(m.ctx, user.ID)
		if err != nil {
			continue
		}
		items, err := listRoutines(m.ctx, db, user.ID, true)
		if err != nil {
			continue
		}
		for _, item := range items {
			desired[workerKey{userID: user.ID, routineID: item.ID}] = item
		}
	}

	var stop []*routineWorker
	var start []*routineWorker
	m.mu.Lock()
	for key, worker := range m.workers {
		item, ok := desired[key]
		if !ok || !worker.SameVersion(item) {
			delete(m.workers, key)
			stop = append(stop, worker)
		}
	}
	for key, item := range desired {
		if m.workers[key] != nil {
			continue
		}
		worker := newRoutineWorker(m.ctx, m.host, m.store, m.fetcher, item)
		m.workers[key] = worker
		start = append(start, worker)
	}
	pending := make(map[workerKey]string, len(m.pending))
	for key, trigger := range m.pending {
		pending[key] = trigger
		delete(m.pending, key)
	}
	m.mu.Unlock()

	for _, worker := range stop {
		worker.Stop()
	}
	for _, worker := range start {
		worker.Start()
	}
	for key, trigger := range pending {
		m.mu.Lock()
		worker := m.workers[key]
		m.mu.Unlock()
		if worker != nil {
			worker.Trigger(trigger)
		}
	}
	return nil
}

type routineWorker struct {
	host    plugins.BackendStartHost
	store   *store.Store
	fetcher *imapclient.Fetcher
	item    routine

	ctx      context.Context
	cancel   context.CancelFunc
	triggers chan string
	wg       sync.WaitGroup
	stopOnce sync.Once
	// authFailures counts the runs a server refused the credentials of since the
	// last one that got through. Only the run loop touches it.
	authFailures int
	// recovered wakes the idle loop out of a long pause once a run got through:
	// what refused it the login may be gone long before the pause is over.
	recovered chan struct{}

	recoveryPollInterval time.Duration
	foregroundTimeout    time.Duration
	appendTimeout        time.Duration
	retryDelayFunc       func(int) time.Duration
	watchSourceMailbox   func(context.Context, store.MailAccount, string, func()) error
	searchSourceMailbox  func(context.Context, store.MailAccount, string, uint32, time.Time) (imapclient.MailboxUIDSearch, error)
	fetchSourceMessages  func(context.Context, store.MailAccount, string, []uint32, func(syncer.FetchedMessage) error) error
	openDestination      func(context.Context, store.MailAccount, string) (destinationSession, error)
}

// destinationSession is the part of an open destination folder a run needs.
type destinationSession interface {
	AppendMessageWithSyncMarkerAt(ctx context.Context, raw []byte, marker string, syncedAt, date time.Time, flags []string) (syncer.FetchedMessage, error)
	UIDValidity() uint32
	Close() error
}

func newRoutineWorker(parent context.Context, host plugins.BackendStartHost, st *store.Store, fetcher *imapclient.Fetcher, item routine) *routineWorker {
	ctx, cancel := context.WithCancel(parent)
	return &routineWorker{host: host, store: st, fetcher: fetcher, item: item,
		ctx: ctx, cancel: cancel, triggers: make(chan string, 1), recovered: make(chan struct{}, 1)}
}

func (w *routineWorker) SameVersion(item routine) bool {
	return w.item.ID == item.ID && w.item.Enabled == item.Enabled &&
		w.item.SourceHost == item.SourceHost && w.item.SourcePort == item.SourcePort &&
		w.item.SourceUsername == item.SourceUsername &&
		w.item.EncryptedSourcePassword == item.EncryptedSourcePassword &&
		w.item.SourceUseTLS == item.SourceUseTLS && w.item.SourceMailbox == item.SourceMailbox &&
		w.item.DestinationAccountID == item.DestinationAccountID &&
		w.item.DestinationMailboxID == item.DestinationMailboxID &&
		w.item.AfterDate.Equal(item.AfterDate) && w.item.MarkerSecret == item.MarkerSecret
}

func (w *routineWorker) Start() {
	w.wg.Add(2)
	go func() {
		defer w.wg.Done()
		w.runLoop()
	}()
	go func() {
		defer w.wg.Done()
		w.idleLoop()
	}()
	if w.storedRetryWait() <= 0 {
		w.Trigger("startup")
	}
}

// storedRetryWait is how much of the pause recorded before a restart is left.
func (w *routineWorker) storedRetryWait() time.Duration {
	if w.item.NextRetryAt.IsZero() {
		return 0
	}
	limit := maxRetryDelay
	if w.pausedForCredentials() {
		limit = remoteAuthenticationRetryDelay(len(remoteAuthenticationRetryDelays))
	}
	return min(max(time.Until(w.item.NextRetryAt), 0), limit)
}

// pausedForCredentials reports whether the routine was waiting out a refused
// login when the process stopped.
func (w *routineWorker) pausedForCredentials() bool {
	return w.item.LastError != "" && isRemoteAuthenticationError(errors.New(w.item.LastError))
}

// storedAuthFailures reads off the length of that pause how many logins had been
// refused, so that the schedule goes on where the restart cut it off.
func (w *routineWorker) storedAuthFailures() int {
	if w.item.NextRetryAt.IsZero() || !w.pausedForCredentials() {
		return 0
	}
	pause := w.item.NextRetryAt.Sub(w.item.LastStartedAt)
	failures := 0
	for failures < len(remoteAuthenticationRetryDelays) && pause >= remoteAuthenticationRetryDelays[failures] {
		failures++
	}
	return failures
}

func (w *routineWorker) Stop() {
	w.stopOnce.Do(w.cancel)
	w.wg.Wait()
}

func (w *routineWorker) Trigger(trigger string) {
	if trigger == "" {
		trigger = "scheduled"
	}
	select {
	case w.triggers <- trigger:
	default:
	}
}

func (w *routineWorker) runLoop() {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	failures := 0
	w.authFailures = w.storedAuthFailures()
	// A routine that was failing before a restart keeps the pause it had earned,
	// or every deploy would send it straight back to the server that had just
	// been refusing it. It is waited out here, where nothing but the reader ends
	// a pause; the ticker and the watch would both cut it short.
	if wait := w.storedRetryWait(); wait > 0 && !w.waitToRetry(wait) {
		return
	}
	for {
		var trigger string
		select {
		case <-w.ctx.Done():
			return
		case trigger = <-w.triggers:
		case <-ticker.C:
			trigger = "scheduled"
		}
		err := w.runOnce(trigger, failures+1)
		if err == nil {
			failures = 0
			w.authFailures = 0
			select {
			case w.recovered <- struct{}{}:
			default:
			}
			continue
		}
		if errors.Is(err, context.Canceled) {
			return
		}
		if errors.Is(err, errRemoteSyncDeferredForRecovery) {
			failures = 0
			w.Trigger("recovery")
			continue
		}
		delay := w.failureDelay(err, failures+1, w.authFailures+1)
		var destination destinationLoginError
		switch {
		case errors.As(err, &destination):
			// The source let this run in before the destination refused it.
			w.authFailures = 0
		case isRemoteAuthenticationError(err):
			w.authFailures++
		default:
			failures++
		}
		if !w.waitToRetry(delay) {
			return
		}
	}
}

// waitToRetry pauses the run loop after a failure and queues the retry. The
// reader asking for a run ends the pause: it can be days long, and they press
// the button because they changed something at the server.
func (w *routineWorker) waitToRetry(delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return false
		case <-timer.C:
			w.Trigger("retry")
			return true
		case trigger := <-w.triggers:
			if trigger == "manual" {
				w.Trigger(trigger)
				return true
			}
		}
	}
}

func (w *routineWorker) idleLoop() {
	failures, authFailures := 0, w.storedAuthFailures()
	// Watching logs in too, so a pause for refused credentials is kept here as
	// well, or every restart would offer the server the wrong password again.
	if wait := w.storedRetryWait(); wait > 0 && w.pausedForCredentials() {
		if !w.waitToWatch(wait) {
			return
		}
	}
	for {
		if w.ctx.Err() != nil {
			return
		}
		if err := waitForMailboxGenerationRecoveryCheck(w.ctx, w.item.UserID, w.recoveryPollEvery(), w.remoteSyncRecoveryPending); err != nil {
			if errors.Is(err, context.Canceled) || w.ctx.Err() != nil {
				return
			}
			failures++
			log.Printf("remote imap sync idle recovery gate user_id=%d routine_id=%d: %s",
				w.item.UserID, w.item.ID, sanitizeRemoteError(err))
			if waitForRemoteSyncChunk(w.ctx, w.retryDelay(failures)) != nil {
				return
			}
			continue
		}
		source := sourceAccount(w.item)
		err := w.watchMailboxUntilRecovery(source, func() {
			w.Trigger("idle")
		})
		if errors.Is(err, context.Canceled) || w.ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRemoteSyncDeferredForRecovery) {
			failures, authFailures = 0, 0
			continue
		}
		delay := w.failureDelay(err, failures+1, authFailures+1)
		if isRemoteAuthenticationError(err) {
			authFailures++
		} else {
			failures++
		}
		log.Printf("remote imap sync idle user_id=%d routine_id=%d: %s",
			w.item.UserID, w.item.ID, sanitizeRemoteError(err))
		if !w.waitToWatch(delay) {
			return
		}
	}
}

// waitToWatch pauses the idle loop, no longer than until a run gets through.
func (w *routineWorker) waitToWatch(delay time.Duration) bool {
	// A run that got through before this pause began says nothing about it.
	select {
	case <-w.recovered:
	default:
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-timer.C:
	case <-w.recovered:
	}
	return true
}

func (w *routineWorker) runOnce(trigger string, failureAttempt int) error {
	db, err := w.store.UserDB(w.ctx, w.item.UserID)
	if err != nil {
		return err
	}
	item, err := getRoutine(w.ctx, db, w.item.UserID, w.item.ID)
	if err != nil {
		return err
	}
	if !item.Enabled {
		return nil
	}
	if err := w.waitForMailboxGenerationRecovery(w.ctx, item.UserID); err != nil {
		return err
	}
	foreground := remoteSyncForegroundReservation{worker: w, userID: item.UserID}
	foregroundCtx, cancelForeground := context.WithTimeout(w.ctx, w.foregroundAcquireTimeout())
	err = foreground.Acquire(foregroundCtx)
	cancelForeground()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && w.ctx.Err() == nil {
			log.Printf("remote imap sync coordinator wait timed out user_id=%d routine_id=%d trigger=%s retry_in=%s",
				item.UserID, item.ID, trigger, retryDelay(failureAttempt))
			return fmt.Errorf("%w: %v", errRemoteSyncCoordinatorTimeout, err)
		}
		return err
	}
	defer foreground.Release()
	if err := beginRoutineRun(w.ctx, db, item); err != nil {
		return err
	}
	runID, err := createRun(w.ctx, db, item.UserID, item.ID, trigger)
	if err != nil {
		return err
	}
	runStatus := newRemoteSyncRunStatus(w.ctx, item.UserID, item.ID, runID, trigger)
	runStatus.Start()
	var scanned, transferred, skipped int64
	var currentUID uint32
	var persistedScanned int64
	persistProgress := func(ctx context.Context) error {
		if !runProgressNeedsFlush(scanned, persistedScanned) {
			return nil
		}
		if err := updateRunProgress(ctx, db, item.UserID, runID, scanned, transferred, skipped, currentUID); err != nil {
			return err
		}
		persistedScanned = scanned
		return nil
	}
	fail := func(runErr error) error {
		_ = persistProgress(context.Background())
		runStatus.Update(scanned, transferred, skipped, currentUID)
		if errors.Is(runErr, context.Canceled) || w.ctx.Err() != nil {
			_ = finishRun(context.Background(), db, item.UserID, runID, "canceled", "")
			_ = queueRoutineRun(context.Background(), db, item)
			runStatus.Finish("canceled", runErr)
			return runErr
		}
		message := sanitizeRemoteError(runErr)
		_ = finishRun(context.Background(), db, item.UserID, runID, "failed", message)
		// A refused login is retried like any other failure, only much later.
		// Servers answer the same way while they are locked or restarting, and a
		// routine switched off for it stayed off until somebody noticed.
		delay := w.failureDelay(runErr, failureAttempt, w.authFailures+1)
		_ = failRoutineRun(context.Background(), db, item, message, time.Now().UTC().Add(delay))
		runStatus.Finish("failed", runErr)
		return runErr
	}
	deferForRecovery := func() error {
		if progressErr := persistProgress(context.Background()); progressErr != nil {
			return fail(progressErr)
		}
		if deferErr := finishDeferredRoutineRun(context.Background(), db, item, runID); deferErr != nil {
			return fail(deferErr)
		}
		runStatus.Update(scanned, transferred, skipped, currentUID)
		runStatus.Finish("deferred", nil)
		return errRemoteSyncDeferredForRecovery
	}
	destinationMailbox, err := w.store.GetMailboxForUser(w.ctx, item.UserID, item.DestinationMailboxID)
	if err != nil || destinationMailbox.AccountID != item.DestinationAccountID {
		return fail(fmt.Errorf("destination mailbox is no longer available"))
	}
	destinationAccount, err := w.store.GetMailAccountForUser(w.ctx, item.UserID, item.DestinationAccountID)
	if err != nil {
		return fail(fmt.Errorf("destination account is no longer available"))
	}
	if sameIMAPEndpoint(item, destinationAccount) {
		return fail(fmt.Errorf("source and destination now resolve to the same IMAP account"))
	}
	search, err := w.searchMailboxUIDsSince(w.ctx, sourceAccount(item), item.SourceMailbox, item.LastSourceUID, item.AfterDate)
	if err != nil {
		return fail(err)
	}
	runStatus.SetTotal(int64(len(search.UIDs)))
	pendingRecovery, err := w.remoteSyncRecoveryPending(w.ctx, item.UserID)
	if err != nil {
		return fail(err)
	}
	if pendingRecovery {
		return deferForRecovery()
	}
	if item.SourceUIDValidity != 0 && item.SourceUIDValidity != search.UIDValidity {
		if err := adoptUIDValidity(w.ctx, db, item.UserID, item.ID, search.UIDValidity); err != nil {
			return fail(err)
		}
		item.SourceUIDValidity = search.UIDValidity
		item.LastSourceUID = 0
		search, err = w.searchMailboxUIDsSince(w.ctx, sourceAccount(item), item.SourceMailbox, 0, item.AfterDate)
		if err != nil {
			return fail(err)
		}
		runStatus.SetTotal(int64(len(search.UIDs)))
		pendingRecovery, err = w.remoteSyncRecoveryPending(w.ctx, item.UserID)
		if err != nil {
			return fail(err)
		}
		if pendingRecovery {
			return deferForRecovery()
		}
	}
	if search.UIDValidity == 0 {
		return fail(fmt.Errorf("source mailbox did not report UIDVALIDITY"))
	}
	refused, err := loadRefusals(w.ctx, db, item, search.UIDValidity, search.UIDs)
	if err != nil {
		return fail(err)
	}
	due, err := refused.due(w.ctx, search.UIDs, time.Now(), trigger == "manual")
	if err != nil {
		return fail(err)
	}
	runStatus.SetTotal(int64(len(due)))
	if len(due) == 0 && refused.stuck() {
		return fail(errDestinationTakesNothing)
	}
	if len(due) == 0 {
		if err := w.ctx.Err(); err != nil {
			return fail(err)
		}
		if err := finishRun(w.ctx, db, item.UserID, runID, "completed", ""); err != nil {
			return fail(err)
		}
		if err := completeRoutineRun(w.ctx, db, item); err != nil {
			runStatus.Finish("failed", err)
			return err
		}
		runStatus.Finish("completed", nil)
		return nil
	}
	openDestination, fetchMessages := w.openDestination, w.fetchSourceMessages
	if openDestination == nil {
		openDestination = func(ctx context.Context, account store.MailAccount, mailbox string) (destinationSession, error) {
			return w.fetcher.OpenSyncDestinationSession(ctx, account, mailbox)
		}
	}
	if fetchMessages == nil {
		fetchMessages = w.fetcher.FetchUIDs
	}
	writer, err := openDestination(w.ctx, destinationAccount, destinationMailbox.Name)
	if err != nil {
		if isRemoteAuthenticationError(err) {
			err = destinationLoginError{err}
		}
		return fail(err)
	}
	defer writer.Close()
	pendingRecovery, err = w.remoteSyncRecoveryPending(w.ctx, item.UserID)
	if err != nil {
		return fail(err)
	}
	if pendingRecovery {
		return deferForRecovery()
	}
	var unrefreshedCopies bool
	flushDestinationRefresh := func() {
		if !unrefreshedCopies {
			return
		}
		w.queueDestinationRefresh(item, destinationAccount, destinationMailbox)
		unrefreshedCopies = false
	}
	totalUIDs := int64(len(due))
	messageDone := func() error {
		if shouldWriteRunProgress(scanned) {
			if err := persistProgress(w.ctx); err != nil {
				return err
			}
		}
		if shouldYieldRemoteSync(scanned, totalUIDs) {
			return foreground.Yield(w.ctx, remoteSyncChunkYield, flushDestinationRefresh)
		}
		return nil
	}
	err = fetchMessages(w.ctx, sourceAccount(item), item.SourceMailbox, due, func(message syncer.FetchedMessage) error {
		if w.mailboxGenerationRecoveryActive(item.UserID) {
			return errRemoteSyncDeferredForRecovery
		}
		scanned++
		currentUID = message.UID
		runStatus.Update(scanned, transferred, skipped, currentUID)
		fingerprint := messageFingerprint(message.Raw)
		handled, err := sourceMessageAlreadyHandled(w.ctx, db, item, search.UIDValidity, message, fingerprint)
		if err != nil {
			return err
		}
		marker, err := imapclient.MessageSyncMarker(item.MarkerSecret, search.UIDValidity, message.UID)
		if err != nil {
			return err
		}
		if handled {
			skipped++
			runStatus.Update(scanned, transferred, skipped, currentUID)
			if err := recordHandledMessage(w.ctx, db, item, search.UIDValidity, message.UID,
				fingerprint, marker, 0, "skipped"); err != nil {
				return err
			}
		} else {
			syncedAt := time.Now().UTC().Truncate(time.Second)
			appendCtx, cancelAppend := context.WithTimeout(w.ctx, w.destinationAppendTimeout())
			appended, err := writer.AppendMessageWithSyncMarkerAt(appendCtx, message.Raw, marker, syncedAt,
				message.InternalDate, message.Flags)
			timedOut := err != nil && w.ctx.Err() == nil && errors.Is(appendCtx.Err(), context.DeadlineExceeded)
			cancelAppend()
			if timedOut {
				// The command ends with whatever a closed socket reads like, which
				// says nothing about the wait that closed it.
				return fmt.Errorf("the destination did not take uid %d within %s: %w",
					message.UID, w.destinationAppendTimeout(), context.DeadlineExceeded)
			}
			var answer imapclient.AppendRefusedError
			if errors.As(err, &answer) && !answer.NotTheMessage() {
				leftOut, noteErr := refused.note(w.ctx, message, answer, time.Now())
				if noteErr != nil {
					return noteErr
				}
				if leftOut {
					log.Printf("remote imap sync left out a message the destination refuses user_id=%d routine_id=%d uid=%d",
						item.UserID, item.ID, message.UID)
					if err := recordHandledMessage(w.ctx, db, item, search.UIDValidity, message.UID,
						fingerprint, marker, 0, "refused"); err != nil {
						return err
					}
				}
				if refused.stuck() {
					return errDestinationTakesNothing
				}
				return messageDone()
			}
			if err != nil {
				return err
			}
			refused.took(message.UID, time.Now())
			transferred++
			runStatus.Update(scanned, transferred, skipped, currentUID)
			unrefreshedCopies = true
			if headerTime, ok := imapclient.SyncTimestampForMarker(appended.Raw, marker); ok {
				syncedAt = headerTime
			}
			destinationSHA256 := ""
			if len(appended.Raw) > 0 {
				destinationSHA256 = messageFingerprint(appended.Raw)
			}
			if err := recordHandledMessageAt(w.ctx, db, item, search.UIDValidity, message.UID,
				fingerprint, marker, appended.UID, "transferred", syncedAt, writer.UIDValidity(), destinationSHA256); err != nil {
				return err
			}
			if transferred == 1 {
				w.queueDestinationRefresh(item, destinationAccount, destinationMailbox)
				unrefreshedCopies = false
			}
		}
		return messageDone()
	})
	if err != nil {
		return handleRemoteSyncFetchError(err, flushDestinationRefresh, deferForRecovery, fail)
	}
	pendingRecovery, err = w.remoteSyncRecoveryPending(w.ctx, item.UserID)
	if err != nil {
		return fail(err)
	}
	if pendingRecovery {
		flushDestinationRefresh()
		return deferForRecovery()
	}
	if err := w.ctx.Err(); err != nil {
		return fail(err)
	}
	if runProgressNeedsFlush(scanned, persistedScanned) {
		if err := persistProgress(w.ctx); err != nil {
			return fail(err)
		}
	}
	flushDestinationRefresh()
	if err := finishRun(w.ctx, db, item.UserID, runID, "completed", ""); err != nil {
		return fail(err)
	}
	if err := completeRoutineRun(w.ctx, db, item); err != nil {
		runStatus.Finish("failed", err)
		return err
	}
	runStatus.Update(scanned, transferred, skipped, currentUID)
	runStatus.Finish("completed", nil)
	return nil
}

func handleRemoteSyncFetchError(fetchErr error, flushDestinationRefresh func(), deferForRecovery func() error, fail func(error) error) error {
	if errors.Is(fetchErr, errRemoteSyncDeferredForRecovery) {
		flushDestinationRefresh()
		return deferForRecovery()
	}
	return fail(fetchErr)
}

func shouldWriteRunProgress(scanned int64) bool {
	if scanned <= 0 {
		return false
	}
	return scanned == 1 || scanned%runProgressWriteEvery == 0
}

func runProgressNeedsFlush(scanned, persistedScanned int64) bool {
	return scanned > 0 && scanned > persistedScanned
}

func shouldYieldRemoteSync(scanned, total int64) bool {
	return scanned > 0 && scanned%remoteSyncChunkSize == 0 && scanned < total
}

func shouldDeferRemoteSyncForRecovery(ctx context.Context, st *store.Store, userID, scanned, total int64) (bool, error) {
	if !shouldYieldRemoteSync(scanned, total) {
		return false, nil
	}
	return remoteSyncRecoveryPending(ctx, st, userID)
}

func remoteSyncRecoveryPending(ctx context.Context, st *store.Store, userID int64) (bool, error) {
	if st == nil {
		return false, errors.New("remote IMAP sync store is not available")
	}
	return st.HasPendingMailboxGenerationRebuildsForUser(ctx, userID)
}

func (w *routineWorker) mailboxGenerationRecoveryActive(userID int64) bool {
	host, ok := w.host.(plugins.MailboxGenerationRecoveryHost)
	return ok && host.MailboxGenerationRecoveryActive(userID)
}

func (w *routineWorker) beginForegroundOperation(ctx context.Context, userID int64) (func(), error) {
	host, ok := w.host.(plugins.ForegroundOperationHost)
	if !ok {
		return func() {}, nil
	}
	release, err := host.BeginForegroundOperation(ctx, userID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return func() {}, nil
	}
	return release, nil
}

func (w *routineWorker) foregroundAcquireTimeout() time.Duration {
	if w != nil && w.foregroundTimeout > 0 {
		return w.foregroundTimeout
	}
	return remoteSyncForegroundAcquireTimeout
}

func (w *routineWorker) destinationAppendTimeout() time.Duration {
	if w != nil && w.appendTimeout > 0 {
		return w.appendTimeout
	}
	return remoteSyncAppendTimeout
}

// destinationLoginError is a login the destination refused. Its password belongs
// to an account of this Rolltop and not to the routine, so correcting it tells
// the routine nothing.
type destinationLoginError struct{ err error }

func (e destinationLoginError) Error() string { return e.err.Error() }
func (e destinationLoginError) Unwrap() error { return e.err }

// failureDelay picks the pause after a failed attempt. Refused logins are
// counted apart from other failures, so a flaky network beforehand does not
// make the first of them wait a day. One the destination refused is tried again
// every hour, because nothing says when its password was corrected.
func (w *routineWorker) failureDelay(err error, failures, authFailures int) time.Duration {
	if isRemoteAuthenticationError(err) && (w == nil || w.retryDelayFunc == nil) {
		var destination destinationLoginError
		if errors.As(err, &destination) {
			authFailures = 1
		}
		return remoteAuthenticationRetryDelay(authFailures)
	}
	var refused imapclient.AppendRefusedError
	if (errors.Is(err, errDestinationTakesNothing) || errors.As(err, &refused) && refused.Full()) && failures > 1 &&
		(w == nil || w.retryDelayFunc == nil) {
		// Every attempt fetches the message anew, and a full mailbox
		// is still full in five minutes.
		return pollInterval
	}
	return w.retryDelay(failures)
}

func (w *routineWorker) retryDelay(failures int) time.Duration {
	if w != nil && w.retryDelayFunc != nil {
		return w.retryDelayFunc(failures)
	}
	return retryDelay(failures)
}

type remoteSyncForegroundReservation struct {
	worker  *routineWorker
	userID  int64
	release func()
}

func (r *remoteSyncForegroundReservation) Acquire(ctx context.Context) error {
	if r == nil || r.worker == nil {
		return errors.New("remote IMAP sync foreground scheduling is not available")
	}
	if r.release != nil {
		return nil
	}
	release, err := r.worker.beginForegroundOperation(ctx, r.userID)
	if err != nil {
		return err
	}
	r.release = release
	// Recovery can be signaled after the preceding wait or yield but before the
	// host grants this turn. Never wait for it while holding the reservation.
	pendingRecovery, err := r.worker.remoteSyncRecoveryPending(ctx, r.userID)
	if err != nil {
		r.Release()
		return err
	}
	if pendingRecovery {
		r.Release()
		return errRemoteSyncDeferredForRecovery
	}
	return nil
}

func (r *remoteSyncForegroundReservation) Release() {
	if r == nil || r.release == nil {
		return
	}
	release := r.release
	r.release = nil
	release()
}

func (r *remoteSyncForegroundReservation) Yield(ctx context.Context, delay time.Duration, betweenTurns func()) error {
	r.Release()
	if betweenTurns != nil {
		betweenTurns()
	}
	if err := waitForRemoteSyncChunk(ctx, delay); err != nil {
		return err
	}
	// Re-acquiring must stay bounded like the initial acquire: an unavailable
	// coordinator would otherwise freeze the copy run mid-flight and leave the
	// routine displayed as syncing forever.
	acquireCtx := ctx
	cancel := func() {}
	if timeout := r.worker.foregroundAcquireTimeout(); timeout > 0 {
		acquireCtx, cancel = context.WithTimeout(ctx, timeout)
	}
	err := r.Acquire(acquireCtx)
	cancel()
	if err != nil && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%w: %v", errRemoteSyncCoordinatorTimeout, err)
	}
	return err
}

func (w *routineWorker) searchMailboxUIDsSince(ctx context.Context, account store.MailAccount, mailbox string, afterUID uint32, since time.Time) (imapclient.MailboxUIDSearch, error) {
	if w.searchSourceMailbox != nil {
		return w.searchSourceMailbox(ctx, account, mailbox, afterUID, since)
	}
	if w.fetcher == nil {
		return imapclient.MailboxUIDSearch{}, errors.New("remote IMAP sync fetcher is not available")
	}
	return w.fetcher.SearchMailboxUIDsSince(ctx, account, mailbox, afterUID, since)
}

func (w *routineWorker) remoteSyncRecoveryPending(ctx context.Context, userID int64) (bool, error) {
	if w.mailboxGenerationRecoveryActive(userID) {
		return true, nil
	}
	return remoteSyncRecoveryPending(ctx, w.store, userID)
}

func waitForRemoteSyncChunk(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func waitForMailboxGenerationRecovery(ctx context.Context, st *store.Store, userID int64, pollInterval time.Duration) error {
	return waitForMailboxGenerationRecoveryCheck(ctx, userID, pollInterval, func(ctx context.Context, userID int64) (bool, error) {
		return remoteSyncRecoveryPending(ctx, st, userID)
	})
}

func waitForMailboxGenerationRecoveryCheck(ctx context.Context, userID int64, pollInterval time.Duration, pending func(context.Context, int64) (bool, error)) error {
	if pending == nil {
		return errors.New("remote IMAP sync recovery gate is not available")
	}
	if pollInterval <= 0 {
		pollInterval = mailboxGenerationRecoveryPollInterval
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		isPending, err := pending(ctx, userID)
		if err != nil {
			return err
		}
		if !isPending {
			return nil
		}
		if err := waitForRemoteSyncChunk(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func waitForMailboxGenerationRecoveryStart(ctx context.Context, st *store.Store, userID int64, pollInterval time.Duration) error {
	return waitForMailboxGenerationRecoveryStartCheck(ctx, userID, pollInterval, func(ctx context.Context, userID int64) (bool, error) {
		return remoteSyncRecoveryPending(ctx, st, userID)
	})
}

func waitForMailboxGenerationRecoveryStartCheck(ctx context.Context, userID int64, pollInterval time.Duration, pending func(context.Context, int64) (bool, error)) error {
	if pending == nil {
		return errors.New("remote IMAP sync recovery gate is not available")
	}
	if pollInterval <= 0 {
		pollInterval = mailboxGenerationRecoveryPollInterval
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		isPending, err := pending(ctx, userID)
		if err != nil {
			return err
		}
		if isPending {
			return nil
		}
		if err := waitForRemoteSyncChunk(ctx, pollInterval); err != nil {
			return err
		}
	}
}

func (w *routineWorker) waitForMailboxGenerationRecovery(ctx context.Context, userID int64) error {
	return waitForRemoteSyncRecoveryWithStatus(ctx, userID, w.item.ID, w.recoveryPollEvery(),
		remoteSyncRecoveryWaitHeartbeatInterval, w.remoteSyncRecoveryPending, log.Printf)
}

func (w *routineWorker) recoveryPollEvery() time.Duration {
	if w.recoveryPollInterval > 0 {
		return w.recoveryPollInterval
	}
	return mailboxGenerationRecoveryPollInterval
}

func (w *routineWorker) watchMailbox(ctx context.Context, source store.MailAccount, mailbox string, onChange func()) error {
	if w.watchSourceMailbox != nil {
		return w.watchSourceMailbox(ctx, source, mailbox, onChange)
	}
	if w.fetcher == nil {
		return errors.New("remote IMAP sync fetcher is not available")
	}
	return w.fetcher.WatchMailbox(ctx, source, mailbox, onChange)
}

func (w *routineWorker) watchMailboxUntilRecovery(source store.MailAccount, onChange func()) error {
	watchCtx, cancel := context.WithCancel(w.ctx)
	monitorDone := make(chan error, 1)
	go func() {
		err := waitForMailboxGenerationRecoveryStartCheck(watchCtx, w.item.UserID, w.recoveryPollEvery(), w.remoteSyncRecoveryPending)
		cancel()
		monitorDone <- err
	}()

	watchErr := w.watchMailbox(watchCtx, source, w.item.SourceMailbox, onChange)
	cancel()
	monitorErr := <-monitorDone
	if w.ctx.Err() != nil {
		return w.ctx.Err()
	}
	if monitorErr == nil {
		return errRemoteSyncDeferredForRecovery
	}
	if !errors.Is(monitorErr, context.Canceled) {
		return monitorErr
	}
	return watchErr
}

func finishDeferredRoutineRun(ctx context.Context, db *sql.DB, item routine, runID int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UTC().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_remote_imap_sync_runs
		SET status = 'deferred', error = '', completed_at = ?
		WHERE user_id = ? AND id = ?`, now, item.UserID, runID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_remote_imap_sync_routines
		SET state = 'queued', last_error = '', next_retry_at = 0, updated_at = ?
		WHERE user_id = ? AND id = ? AND enabled = 1`, now, item.UserID, item.ID); err != nil {
		return err
	}
	return tx.Commit()
}

func sourceMessageAlreadyHandled(ctx context.Context, db *sql.DB, item routine, uidValidity uint32, message syncer.FetchedMessage, fingerprint string) (bool, error) {
	if imapclient.HasSyncMarkerForTask(message.Raw, item.MarkerSecret) {
		return true, nil
	}
	return messageAlreadyHandled(ctx, db, item.UserID, item.ID, uidValidity, message.UID, fingerprint)
}

func (w *routineWorker) queueDestinationRefresh(item routine, account store.MailAccount, mailbox store.Mailbox) {
	refreshHost, ok := w.host.(plugins.AccountMailboxSyncHost)
	if !ok {
		return
	}
	if err := refreshHost.QueueAccountMailboxSync(w.ctx, item.UserID, account.ID, mailbox.Name); err != nil && w.ctx.Err() == nil {
		log.Printf("remote imap sync destination refresh user_id=%d routine_id=%d: %v", item.UserID, item.ID, err)
	}
}

func sourceAccount(item routine) store.MailAccount {
	return store.MailAccount{
		ID: item.ID, UserID: item.UserID, Host: item.SourceHost, Port: item.SourcePort,
		Username: item.SourceUsername, EncryptedPassword: item.EncryptedSourcePassword,
		UseTLS: item.SourceUseTLS,
	}
}

func adoptUIDValidity(ctx context.Context, db *sql.DB, userID, routineID int64, uidValidity uint32) error {
	_, err := db.ExecContext(ctx, `UPDATE plugin_remote_imap_sync_routines
		SET source_uidvalidity = ?, last_source_uid = 0, updated_at = ?
		WHERE user_id = ? AND id = ?`, uidValidity, time.Now().UTC().Unix(), userID, routineID)
	return err
}

func messageFingerprint(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}

// maxRetryDelay caps a routine's failure backoff, and bounds how long a
// restarted worker honors a stored next_retry_at.
const maxRetryDelay = 5 * time.Minute

func retryDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	shift := failures - 1
	if shift > 6 {
		shift = 6
	}
	delay := 5 * time.Second * time.Duration(1<<shift)
	if delay > maxRetryDelay {
		return maxRetryDelay
	}
	return delay
}

// remoteAuthenticationRetryDelays spaces the attempts after a refused login far
// enough apart that no provider locks the account over them.
var remoteAuthenticationRetryDelays = [...]time.Duration{time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 48 * time.Hour}

func remoteAuthenticationRetryDelay(failures int) time.Duration {
	index := min(max(failures, 1), len(remoteAuthenticationRetryDelays)) - 1
	return remoteAuthenticationRetryDelays[index]
}
