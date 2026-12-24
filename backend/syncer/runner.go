// File overview: Serialized sync runner that queues normal and priority sync jobs.

package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"rolltop/backend/store"
)

// Inbox polling is a freshness path, not an unbounded repair job. Each pass
// checkpoints incrementally and may resume on the next poll.
const liveInboxSyncTurnTimeout = 90 * time.Second

// Every ordinary folder sync is incremental and checkpoints its UID after each
// stored batch. Bound one folder turn so a silent IMAP command cannot keep an
// account-wide pass (and its visible sync run) alive forever; the next
// scheduled pass resumes from the durable UID checkpoint.
const ordinaryMailboxSyncTurnTimeout = 3 * time.Minute

// A first mirror of a large folder needs many turns, and every turn pays for its
// own plan: STATUS, a remote UID listing, and the local UID set. A folder that
// has already paused on its budget therefore earns a longer next turn, doubling
// up to this ceiling, so the time goes into fetching bodies instead of
// replanning. The ceiling keeps one folder from owning the account pass, and the
// budget drops back to the freshness timeout as soon as a turn finishes cleanly.
const maxMailboxSyncTurnTimeout = 10 * time.Minute
const senderStatsRefreshTimeout = 2 * time.Minute

// Attachment indexing is derived, replayable work. Most stages honor cancellation,
// but MIME and external document parsing can be inside an uncancellable call when a
// mail sync asks the worker to yield. Do not let that background work starve the
// durable incremental sync indefinitely.
const attachmentIndexYieldTimeout = 15 * time.Second

type runnerMailboxCancellation struct {
	userID int64
	cancel context.CancelFunc
}

// Runner serializes sync work per user/mailbox and launches background indexing follow-ups.
type Runner struct {
	Service *Service
	ctx     context.Context

	mu                         sync.Mutex
	autoRunning                map[int64]bool
	autoPlanning               map[int64]bool
	autoCancels                map[int64]context.CancelFunc
	mailboxRunning             map[string]bool
	mailboxCancels             map[string]runnerMailboxCancellation
	runControls                map[int64]runnerSyncRunControl
	workActivities             map[string]runnerWorkActivity
	mailboxPending             map[string]bool
	accountMailboxPending      map[string]bool
	mailboxTurnBudgets         map[string]time.Duration
	foregroundRunning          map[int64]int
	foregroundDone             map[int64]chan struct{}
	foregroundDeferredAuto     map[int64]bool
	foregroundDeferredBoxes    map[int64]map[string]string
	foregroundDeferredAccts    map[int64]map[string]deferredAccountMailbox
	autoDeferredAccts          map[int64]map[string]deferredAccountMailbox
	attachmentPending          map[int64]bool
	attachmentCancels          map[int64]context.CancelFunc
	attachmentDone             map[int64]chan struct{}
	attachmentResumeAfterStats map[int64]bool
	attachmentRetryTimers      map[int64]*time.Timer
	attachmentRetryEpoch       map[int64]uint64
	senderStatsPending         map[int64]bool
	senderStatsRunning         map[int64]bool
	senderStatsCancels         map[int64]context.CancelFunc
	senderStatsDone            map[int64]chan struct{}
	generationRecoveryUsers    map[int64]bool
	generationRecoveryRuns     map[int64]bool
	generationRecoveryReplay   map[int64]bool
	generationRecoveryEpoch    map[int64]uint64
	generationRecoveryAccounts map[int64]map[int64]bool
	generationRecoveryTargets  map[int64]map[string]bool
	generationRecoveryKnown    map[int64]bool
	generationRecoveryCursor   map[int64]int64
	generationRecoveryActive   map[int64]generationRecoveryActivity
	generationRecoveryQueues   map[int64][]generationRecoveryQueueTarget
	generationRecoveryQueueLog map[int64]generationRecoveryQueueLogState
	generationRecoveryAuto     map[int64]bool
	generationRecoveryBoxes    map[int64]map[string]string
	generationRecoveryAccts    map[int64]map[string]deferredAccountMailbox
	arrivalScheduler           *inboxArrivalScheduler
	healthMu                   sync.Mutex
	accountHealth              map[accountHealthKey]*accountHealth
	accountBackoffBaseOverride time.Duration
	rebuildRecoveryRunning     bool
	rebuildRecoveryInterval    time.Duration
	generationRecoveryTimeout  time.Duration
	liveInboxSyncTimeout       time.Duration
	senderStatsTimeout         time.Duration
	// barrierWaitOverride replaces exclusiveWriterWaitTimeout on both waits
	// that use it. Tests set it; zero means the constant.
	barrierWaitOverride       time.Duration
	attachmentYieldTimeout    time.Duration
	rebuildRecoveryWake       chan struct{}
	recoverySlots             chan struct{}
	rebuildRecoveryBeforeStop func()
	queueRebuildMailbox       func(store.PendingMailboxGenerationRebuild)
	replayGenerationRecovery  func(generationRecoveryReplay)
	refreshSenderStatsForUser func(context.Context, int64) error
	indexAttachmentsForUser   func(context.Context, int64, int) (int, error)
	classifyCategoriesForUser func(context.Context, int64, int) (int, error)
	scanDeliveriesForUser     func(context.Context, int64, int) (int, error)
	scanInvoicesForUser       func(context.Context, int64, int) (int, error)
	scanTravelForUser         func(context.Context, int64, int) (int, error)
}

// NewRunner builds a process-lifetime scheduler using a background context. The
// main package uses NewRunnerWithContext so shutdown can interrupt running jobs.
func NewRunner(service *Service) *Runner {
	return NewRunnerWithContext(context.Background(), service)
}

// NewRunnerWithContext wires cancellation into all future jobs. When startup or
// shutdown cancels ctx, new sync jobs are refused and active jobs report
// interruption through syncAccount's deferred finish.
func NewRunnerWithContext(ctx context.Context, service *Service) *Runner {
	if ctx == nil {
		ctx = context.Background()
	}
	runner := &Runner{
		Service:                    service,
		ctx:                        ctx,
		autoRunning:                map[int64]bool{},
		autoPlanning:               map[int64]bool{},
		autoCancels:                map[int64]context.CancelFunc{},
		mailboxRunning:             map[string]bool{},
		mailboxCancels:             map[string]runnerMailboxCancellation{},
		runControls:                map[int64]runnerSyncRunControl{},
		workActivities:             map[string]runnerWorkActivity{},
		mailboxPending:             map[string]bool{},
		accountMailboxPending:      map[string]bool{},
		mailboxTurnBudgets:         map[string]time.Duration{},
		foregroundRunning:          map[int64]int{},
		foregroundDone:             map[int64]chan struct{}{},
		foregroundDeferredAuto:     map[int64]bool{},
		foregroundDeferredBoxes:    map[int64]map[string]string{},
		foregroundDeferredAccts:    map[int64]map[string]deferredAccountMailbox{},
		autoDeferredAccts:          map[int64]map[string]deferredAccountMailbox{},
		attachmentPending:          map[int64]bool{},
		attachmentCancels:          map[int64]context.CancelFunc{},
		attachmentDone:             map[int64]chan struct{}{},
		attachmentResumeAfterStats: map[int64]bool{},
		attachmentRetryTimers:      map[int64]*time.Timer{},
		attachmentRetryEpoch:       map[int64]uint64{},
		senderStatsPending:         map[int64]bool{},
		senderStatsRunning:         map[int64]bool{},
		senderStatsCancels:         map[int64]context.CancelFunc{},
		senderStatsDone:            map[int64]chan struct{}{},
		generationRecoveryUsers:    map[int64]bool{},
		generationRecoveryRuns:     map[int64]bool{},
		generationRecoveryReplay:   map[int64]bool{},
		generationRecoveryEpoch:    map[int64]uint64{},
		generationRecoveryAccounts: map[int64]map[int64]bool{},
		generationRecoveryTargets:  map[int64]map[string]bool{},
		generationRecoveryKnown:    map[int64]bool{},
		generationRecoveryCursor:   map[int64]int64{},
		generationRecoveryActive:   map[int64]generationRecoveryActivity{},
		generationRecoveryQueues:   map[int64][]generationRecoveryQueueTarget{},
		generationRecoveryQueueLog: map[int64]generationRecoveryQueueLogState{},
		generationRecoveryAuto:     map[int64]bool{},
		generationRecoveryBoxes:    map[int64]map[string]string{},
		generationRecoveryAccts:    map[int64]map[string]deferredAccountMailbox{},
		attachmentYieldTimeout:     attachmentIndexYieldTimeout,
		rebuildRecoveryWake:        make(chan struct{}, 1),
		recoverySlots:              make(chan struct{}, maxConcurrentGenerationRecoveries),
	}
	runner.arrivalScheduler = newInboxArrivalScheduler(ctx, runner.finalizePendingInboxArrivals, runner.notifyInboxArrivals)
	if service != nil {
		service.DeferMailboxGenerationRebuilds = true
		service.ScheduleInboxArrival = runner.ScheduleInboxArrival
		service.MailboxGenerationRecoveryStarted = runner.signalMailboxGenerationRecoveryFromContext
		service.RegisterRunCancel = runner.registerSyncRunCancel
		service.UnregisterRunCancel = runner.unregisterSyncRunControl
		service.AccountSyncOutcome = runner.RecordAccountSyncOutcome
	}
	if done := ctx.Done(); done != nil {
		go func() {
			<-done
			runner.cancelAllAttachmentRetryTimers()
		}()
	}
	return runner
}

func (r *Runner) context() context.Context {
	if r.ctx == nil {
		return context.Background()
	}
	return r.ctx
}

// lockAfterSenderStats waits for the tenant's derived sender-stat writer, then
// returns with r.mu held. Rechecking under the same mutex closes the admission
// race where a new refresh could otherwise start between waiting and reserving
// a mailbox writer.
//
// Bounded by the same budget as the foreground barrier. The refresh it waits on
// runs under a timeout of its own, but that bounds the context, not the
// goroutine: work that stops observing cancellation keeps running, and
// senderStatsDone is closed only when the goroutine returns. These callers are
// HTTP handlers -- the queueing reserves behind QueueAccountMailboxes reach
// here from filing a message, rebuilding a folder and starting a plugin -- so
// an unbounded wait here is a request that never answers.
func (r *Runner) lockAfterSenderStats(userID int64) bool {
	waitCtx, cancel := context.WithTimeout(r.context(), r.barrierWait())
	defer cancel()
	locked := r.lockAfterSenderStatsCtx(waitCtx, userID)
	if !locked && r.context().Err() == nil && waitCtx.Err() != nil {
		log.Printf("sync admission gave up waiting for the sender-stat writer user_id=%d waited=%s", userID, r.barrierWait())
	}
	return locked
}

// lockAfterSenderStatsCtx is lockAfterSenderStats bounded by a caller-supplied
// wait context, so an HTTP request or a per-tenant scheduler budget stops
// waiting without the whole runner having to stop.
func (r *Runner) lockAfterSenderStatsCtx(waitCtx context.Context, userID int64) bool {
	if waitCtx == nil {
		waitCtx = r.context()
	}
	for r.context().Err() == nil && waitCtx.Err() == nil {
		r.mu.Lock()
		if !r.senderStatsRunning[userID] {
			return true
		}
		done := r.senderStatsDone[userID]
		r.mu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-waitCtx.Done():
			return false
		case <-r.context().Done():
			return false
		}
	}
	return false
}

// exclusiveWriterWaitTimeout bounds an admission wait that brought no deadline
// of its own. The barrier it waits on is released by whoever holds it, so a
// holder that never lets go used to mean a wait that never ends -- and these
// callers are HTTP handlers: the sync webhook walks every user serially, so one
// tenant's stuck barrier held the request open and every user behind them never
// got their INBOX. Timing out reports the tenant as busy, which is a true
// answer and one the next pass retries.
//
// The same budget bounds how long a barrier is held for workers that have not
// checkpointed after its own caller gave up, so a barrier cannot outlive the
// patience of everything waiting on it.
//
// Five minutes because a legitimate foreground turn plus the checkpointing of
// the workers it preempts is a slow operation on a large mailbox, and cutting
// one short would refuse sync for a tenant who is merely working.
const exclusiveWriterWaitTimeout = 5 * time.Minute

// barrierWait is how long either barrier wait gives up after.
func (r *Runner) barrierWait() time.Duration {
	if r.barrierWaitOverride > 0 {
		return r.barrierWaitOverride
	}
	return exclusiveWriterWaitTimeout
}

// lockAfterExclusiveWriters waits for the tenant's foreground barrier under
// exclusiveWriterWaitTimeout.
func (r *Runner) lockAfterExclusiveWriters(userID int64) bool {
	return r.lockAfterExclusiveWritersWithin(nil, userID)
}

// lockAfterExclusiveWritersWithin bounds the wait by the caller's context as
// well as by the per-tenant budget, so a caller that waits for several tenants
// in turn can cap the whole of it. A nil context means the budget alone.
func (r *Runner) lockAfterExclusiveWritersWithin(callerCtx context.Context, userID int64) bool {
	timeout := r.barrierWait()
	parent := r.context()
	if callerCtx != nil {
		parent = callerCtx
	}
	waitCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	locked := r.lockAfterExclusiveWritersCtx(waitCtx, userID)
	// Only the budget expiring is worth a line, and only when it was the budget
	// that ended the wait. A runner shutting down refuses everything by design
	// and says so elsewhere, and a caller that went away -- a closed request --
	// did not wait the budget out, so reporting that it did would be untrue.
	callerAlive := callerCtx == nil || callerCtx.Err() == nil
	if !locked && r.context().Err() == nil && callerAlive && waitCtx.Err() != nil {
		log.Printf("sync admission gave up waiting for the foreground barrier user_id=%d waited=%s", userID, timeout)
	}
	return locked
}

func (r *Runner) lockAfterExclusiveWritersCtx(waitCtx context.Context, userID int64) bool {
	if waitCtx == nil {
		waitCtx = r.context()
	}
	for r.context().Err() == nil && waitCtx.Err() == nil {
		if !r.lockAfterSenderStatsCtx(waitCtx, userID) {
			return false
		}
		if r.foregroundRunning[userID] == 0 {
			return true
		}
		done := r.foregroundDone[userID]
		r.mu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-waitCtx.Done():
			return false
		case <-r.context().Done():
			return false
		}
	}
	return false
}

// Start begins an account-wide sync for one user if one is not already running.
// It plans folders first, then runs them serially as mailbox jobs so per-folder
// progress and priority reruns stay visible.
func (r *Runner) Start(userID int64) bool {
	return r.StartWithinContext(r.context(), userID)
}

// StartWithinContext is Start with the admission wait bounded by waitCtx. The
// spawned sync itself still runs on the runner's own context: waitCtx only
// stops this caller from blocking on the tenant's exclusive writers — an HTTP
// request handler, or the scheduler visiting many tenants, must not hang for
// as long as one tenant's foreground operation runs.
func (r *Runner) StartWithinContext(waitCtx context.Context, userID int64) bool {
	ctx := r.context()
	if ctx.Err() != nil {
		return false
	}
	if !r.lockAfterExclusiveWritersCtx(waitCtx, userID) {
		return false
	}
	if r.generationRecoveryGatedLocked(userID) {
		r.deferGenerationRecoveryAutoLocked(userID)
		r.mu.Unlock()
		return false
	}
	if r.autoRunning[userID] {
		r.mu.Unlock()
		return false
	}
	r.autoRunning[userID] = true
	r.autoPlanning[userID] = true
	ctx, cancel := context.WithCancel(ctx)
	r.autoCancels[userID] = cancel
	r.startWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkAccountSync, userID), runnerWorkActivity{
		kind:   runnerWorkAccountSync,
		userID: userID,
	})
	r.pauseAttachmentIndexLocked(userID)
	r.mu.Unlock()

	go func() {
		planning := true
		releasePlanning := func() {
			if !planning {
				return
			}
			r.mu.Lock()
			delete(r.autoPlanning, userID)
			r.mu.Unlock()
			planning = false
		}
		defer func() {
			cancel()
			releasePlanning()
			r.mu.Lock()
			delete(r.autoRunning, userID)
			delete(r.autoCancels, userID)
			r.finishWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkAccountSync, userID))
			deferredAccountMailboxes := r.takeAutoDeferredAccountMailboxesLocked(userID)
			r.mu.Unlock()
			for _, request := range deferredAccountMailboxes {
				r.QueueAccountMailboxes(userID, request.accountID, []string{request.mailbox})
			}
			r.refreshGenerationRecoveryGateForUser(r.context(), userID)
			r.RefreshSenderStats(userID)
			r.StartAttachmentIndex(userID)
		}()
		if err := r.waitForAttachmentIndex(ctx, userID); err != nil {
			return
		}
		mailboxes, err := r.Service.AutoMailboxNames(ctx, userID)
		if err != nil {
			log.Printf("plan sync user_id=%d: %v", userID, err)
			return
		}
		releasePlanning()
		// Account-wide sync is deliberately decomposed into mailbox jobs. That
		// keeps long archive backfills visible and allows foreground INBOX work
		// to proceed without waiting behind unrelated folders.
		for _, mailbox := range mailboxes {
			if ctx.Err() != nil {
				return
			}
			if !r.runMailboxes(userID, []string{mailbox}) {
				log.Printf("sync user_id=%d mailbox=%s skipped: already running", userID, mailbox)
			}
		}
	}()
	return true
}

// StartMailboxes schedules named folders across all accounts for a user. It is
// used after operations that should refresh source/destination mailboxes.
func (r *Runner) StartMailboxes(userID int64, mailboxes []string) bool {
	return r.StartMailboxesWithinContext(nil, userID, mailboxes)
}

// StartMailboxesWithinContext is StartMailboxes bounded by a caller-supplied
// wait context. A caller that starts several users in turn needs this: the
// admission budget is per tenant, so without one budget over the whole call a
// handler walking every user pays it once per stuck tenant, and a request that
// nobody is waiting for any more keeps going through the rest of the list.
// A nil context means the runner's own, which is the per-tenant budget alone.
func (r *Runner) StartMailboxesWithinContext(waitCtx context.Context, userID int64, mailboxes []string) bool {
	if r.context().Err() != nil {
		return false
	}
	if waitCtx != nil && waitCtx.Err() != nil {
		return false
	}
	mailboxes = uniqueMailboxes(mailboxes)
	if len(mailboxes) == 0 {
		return false
	}
	keys, ok := r.reserveMailboxesWithinContext(waitCtx, userID, mailboxes)
	if !ok {
		return false
	}
	go func() {
		r.runReservedMailboxes(userID, mailboxes, keys)
		r.refreshGenerationRecoveryGateForUser(r.context(), userID)
		r.RefreshSenderStats(userID)
		r.StartAttachmentIndex(userID)
	}()
	return true
}

// StartAccountMailboxes reserves account-qualified folder keys so identical
// mailbox names on different IMAP servers do not block each other unnecessarily.
func (r *Runner) StartAccountMailboxes(userID, accountID int64, mailboxes []string) bool {
	if r.context().Err() != nil {
		return false
	}
	mailboxes = uniqueMailboxes(mailboxes)
	if len(mailboxes) == 0 || accountID <= 0 {
		return false
	}
	keys, ok := r.reserveAccountMailboxes(userID, accountID, mailboxes)
	if !ok {
		return false
	}
	go func() {
		r.runReservedAccountMailboxes(userID, accountID, mailboxes, keys)
		r.refreshGenerationRecoveryGateForUser(r.context(), userID)
		r.RefreshSenderStats(userID)
		r.StartAttachmentIndex(userID)
	}()
	return true
}

// QueueAccountMailboxes guarantees one account-qualified sync pass. If the
// destination is already reserved, the active job launches one follow-up pass
// after releasing it. Backend plugins use this after IMAP APPEND so the new
// remote message is mirrored without syncing same-named folders on every
// account.
func (r *Runner) QueueAccountMailboxes(userID, accountID int64, mailboxes []string) bool {
	if r.context().Err() != nil {
		return false
	}
	mailboxes = uniqueMailboxes(mailboxes)
	if len(mailboxes) == 0 || accountID <= 0 {
		return false
	}
	for _, mailbox := range mailboxes {
		names := []string{mailbox}
		keys, reserved := r.reserveOrQueueAccountMailboxes(userID, accountID, names)
		if !reserved {
			continue
		}
		go func(names []string, keys []string) {
			r.runReservedAccountMailboxes(userID, accountID, names, keys)
			r.refreshGenerationRecoveryGateForUser(r.context(), userID)
			r.RefreshSenderStats(userID)
			r.StartAttachmentIndex(userID)
		}(names, keys)
	}
	return true
}

// QueueWatchedMailbox syncs a folder the server just reported a change in. The
// report proves that the server answers for the folder, so a pause it is still
// in ends: nothing else would fetch the mail before the next scheduled sync.
func (r *Runner) QueueWatchedMailbox(userID, accountID int64, mailbox string) bool {
	r.Service.RetryMailboxesNow(userID, accountID, mailbox)
	return r.QueueAccountMailboxes(userID, accountID, []string{mailbox})
}

// StartMailboxMaintenance reserves one account/mailbox and runs local maintenance in the background.
// Work on another mailbox of the same account may continue concurrently. A
// pending generation recovery blocks admission and cancels active maintenance.
func (r *Runner) StartMailboxMaintenance(userID int64, mailbox store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.startMailboxMaintenance(userID, mailbox, label, false, nil, fn)
}

// StartMailboxMaintenanceWithSetup reserves one account/mailbox, waits for any
// attachment-index worker to stop, and then applies setup synchronously while
// the reservation is held. This is for settings changes that must become
// visible before their asynchronous maintenance starts without leaving a race
// window for sync, purge, or rebuild work on the same mailbox.
func (r *Runner) StartMailboxMaintenanceWithSetup(userID int64, mailbox store.Mailbox, label string, setup func(context.Context) error, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	if setup == nil {
		return store.SyncRun{}, false, fmt.Errorf("maintenance setup function is required")
	}
	return r.startMailboxMaintenance(userID, mailbox, label, false, setup, fn)
}

// StartMailboxMaintenanceToCompletion runs an explicit user-requested task
// under a mailbox reservation until it completes or the server stops. Unlike
// ordinary sync maintenance, mailbox-generation recovery cannot interrupt it
// midway and turn one requested rebuild into a sequence of fresh attempts.
func (r *Runner) StartMailboxMaintenanceToCompletion(userID int64, mailbox store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.StartMailboxMaintenanceWithSetup(userID, mailbox, label, func(context.Context) error { return nil }, fn)
}

// StartMailboxSearchRebuildToCompletion runs a full-text rebuild to completion
// like StartMailboxMaintenanceToCompletion, but marks the reservation as
// search-only. A rebuild re-derives search documents from durable SQLite rows
// and converges with concurrent inserts, so foreground operations such as
// sending do not have to wait behind it.
func (r *Runner) StartMailboxSearchRebuildToCompletion(userID int64, mailbox store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.startMailboxMaintenance(userID, mailbox, label, true, func(context.Context) error { return nil }, fn)
}

func (r *Runner) startMailboxMaintenance(userID int64, mailbox store.Mailbox, label string, searchOnly bool, setup func(context.Context) error, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	ctx := r.context()
	if ctx.Err() != nil {
		return store.SyncRun{}, false, nil
	}
	if r.Service == nil || r.Service.Store == nil {
		return store.SyncRun{}, false, fmt.Errorf("sync service is not configured")
	}
	if fn == nil {
		return store.SyncRun{}, false, fmt.Errorf("maintenance function is required")
	}
	mailboxes := uniqueMailboxes([]string{mailbox.Name})
	if userID <= 0 || mailbox.AccountID <= 0 || len(mailboxes) == 0 {
		return store.SyncRun{}, false, fmt.Errorf("mailbox is required")
	}
	keys, ok := r.reserveAccountMailboxesForMaintenance(userID, mailbox.AccountID, mailboxes, searchOnly)
	if !ok {
		return store.SyncRun{}, false, nil
	}
	// A setup-backed maintenance task changes durable state before its
	// asynchronous body starts. Register its ordinary cancellation before that
	// mutation so a pending generation-recovery signal is observed. Once setup
	// commits, the body is deliberately handed to a root-scoped context: it must
	// finish the matching index transition instead of yielding halfway between
	// the SQLite setting and Bleve.
	var finishSetupContext func()
	if setup != nil {
		ctx, finishSetupContext = r.ordinaryMailboxContext(userID, keys, false)
		if err := ctx.Err(); err != nil {
			finishSetupContext()
			r.releaseMailboxMaintenanceReservation(userID, mailbox.AccountID, mailboxes, keys)
			r.StartAttachmentIndex(userID)
			return store.SyncRun{}, true, err
		}
	}
	finishSetup := func() {
		if finishSetupContext != nil {
			finishSetupContext()
			finishSetupContext = nil
		}
	}
	if err := r.waitForAttachmentIndex(ctx, userID); err != nil {
		finishSetup()
		r.releaseMailboxMaintenanceReservation(userID, mailbox.AccountID, mailboxes, keys)
		return store.SyncRun{}, true, err
	}
	run, err := r.Service.Store.CreateSyncRun(context.Background(), userID, mailbox.AccountID)
	if err != nil {
		finishSetup()
		r.releaseMailboxMaintenanceReservation(userID, mailbox.AccountID, mailboxes, keys)
		r.StartAttachmentIndex(userID)
		return store.SyncRun{}, true, err
	}
	progress := store.SyncProgress{MailboxesTotal: 1, CurrentMailbox: mailbox.Name, LatestNewFrom: "rolltop:maintenance", LatestNewSubject: label}
	if err := r.Service.Store.UpdateSyncRunProgress(context.Background(), userID, run.ID, progress); err != nil {
		// CreateSyncRun already committed this row as "running", and no worker
		// goroutine starts below to ever finish it. Without this the row is a
		// phantom job the user cannot cancel until stale-run or restart recovery
		// notices it much later.
		r.Service.failSyncRunInit(userID, run.ID, progress, err)
		finishSetup()
		r.releaseMailboxMaintenanceReservation(userID, mailbox.AccountID, mailboxes, keys)
		r.StartAttachmentIndex(userID)
		return store.SyncRun{}, true, err
	}
	if setup != nil {
		if err := setup(ctx); err != nil {
			finishErr := r.Service.Store.FinishSyncRun(context.Background(), userID, run.ID, "failed", progress, err.Error())
			finishSetup()
			r.releaseMailboxMaintenanceReservation(userID, mailbox.AccountID, mailboxes, keys)
			r.StartAttachmentIndex(userID)
			r.Service.notify(userID)
			return run, true, errors.Join(err, finishErr)
		}
		finishSetup()
	}
	r.Service.notify(userID)
	if setup != nil {
		go r.runReservedCommittedMailboxMaintenance(userID, mailbox.AccountID, mailboxes, keys, run.ID, progress, fn)
	} else {
		go r.runReservedMailboxMaintenance(userID, mailbox.AccountID, mailboxes, keys, run.ID, progress, fn)
	}
	return run, true, nil
}

// StartAccountMaintenance reserves all known folders for one account and runs a
// local maintenance task in the background. It is used for destructive local
// cache work such as deleting an IMAP account from Rolltop.
func (r *Runner) StartAccountMaintenance(userID int64, account store.MailAccount, mailboxes []store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.startAccountMaintenance(userID, account, mailboxes, label, false, false, fn)
}

// StartAccountMaintenanceToCompletion is the account-wide counterpart to
// StartMailboxMaintenanceToCompletion for an explicit user-requested task.
func (r *Runner) StartAccountMaintenanceToCompletion(userID int64, account store.MailAccount, mailboxes []store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.startAccountMaintenance(userID, account, mailboxes, label, true, false, fn)
}

// StartAccountSearchRebuildToCompletion is the account-wide counterpart to
// StartMailboxSearchRebuildToCompletion: the rebuild is search-only, so
// foreground operations proceed while it runs.
func (r *Runner) StartAccountSearchRebuildToCompletion(userID int64, account store.MailAccount, mailboxes []store.Mailbox, label string, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	return r.startAccountMaintenance(userID, account, mailboxes, label, true, true, fn)
}

func (r *Runner) startAccountMaintenance(userID int64, account store.MailAccount, mailboxes []store.Mailbox, label string, runToCompletion, searchOnly bool, fn func(context.Context, int64, *store.SyncProgress) error) (store.SyncRun, bool, error) {
	ctx := r.context()
	if ctx.Err() != nil {
		return store.SyncRun{}, false, nil
	}
	if r.Service == nil || r.Service.Store == nil {
		return store.SyncRun{}, false, fmt.Errorf("sync service is not configured")
	}
	if fn == nil {
		return store.SyncRun{}, false, fmt.Errorf("maintenance function is required")
	}
	names := mailboxNamesForReservation(mailboxes)
	if len(names) == 0 {
		names = []string{"__account__"}
	}
	keys, ok := r.reserveAccountMailboxesForMaintenance(userID, account.ID, names, searchOnly)
	if !ok {
		return store.SyncRun{}, false, nil
	}
	if err := r.waitForAttachmentIndex(ctx, userID); err != nil {
		r.releaseMailboxMaintenanceReservation(userID, account.ID, names, keys)
		return store.SyncRun{}, true, err
	}
	run, err := r.Service.Store.CreateSyncRun(context.Background(), userID, account.ID)
	if err != nil {
		r.releaseMailboxMaintenanceReservation(userID, account.ID, names, keys)
		r.StartAttachmentIndex(userID)
		return store.SyncRun{}, true, err
	}
	progress := store.SyncProgress{
		MailboxesTotal:   len(mailboxes),
		CurrentMailbox:   accountMaintenanceLabel(account),
		LatestNewFrom:    "rolltop:maintenance",
		LatestNewSubject: label,
	}
	if err := r.Service.Store.UpdateSyncRunProgress(context.Background(), userID, run.ID, progress); err != nil {
		// Same lifecycle gap as the mailbox-scoped path above: the row this call
		// created stays "running" forever unless it is finalized here, because no
		// worker goroutine starts below to do it later.
		r.Service.failSyncRunInit(userID, run.ID, progress, err)
		r.releaseMailboxMaintenanceReservation(userID, account.ID, names, keys)
		r.StartAttachmentIndex(userID)
		return store.SyncRun{}, true, err
	}
	r.Service.notify(userID)
	if runToCompletion {
		go r.runReservedCommittedMailboxMaintenance(userID, account.ID, names, keys, run.ID, progress, fn)
	} else {
		go r.runReservedMailboxMaintenance(userID, account.ID, names, keys, run.ID, progress, fn)
	}
	return run, true, nil
}

func (r *Runner) runReservedMailboxMaintenance(userID, accountID int64, mailboxes []string, keys []string, runID int64, progress store.SyncProgress, fn func(context.Context, int64, *store.SyncProgress) error) {
	ctx, finishContext := r.ordinaryMailboxContext(userID, keys, false)
	ctx, cancel := context.WithCancel(ctx)
	r.registerSyncRunCancel(userID, runID, cancel)
	defer r.unregisterSyncRunControl(runID)
	defer cancel()
	r.runReservedMailboxMaintenanceWithContext(ctx, finishContext, userID, accountID, mailboxes, keys, runID, progress, fn)
}

func (r *Runner) runReservedCommittedMailboxMaintenance(userID, accountID int64, mailboxes []string, keys []string, runID int64, progress store.SyncProgress, fn func(context.Context, int64, *store.SyncProgress) error) {
	// Run-to-completion maintenance stays out of mailboxCancels on purpose —
	// generation recovery must not preempt it — but the user's own cancel
	// request still has to reach it, so the run registers its cancellation
	// under its run id like every other cancellable run.
	ctx, finishContext := context.WithCancel(r.context())
	ctx, cancel := context.WithCancel(ctx)
	r.registerSyncRunCancel(userID, runID, cancel)
	defer r.unregisterSyncRunControl(runID)
	defer cancel()
	r.runReservedMailboxMaintenanceWithContext(ctx, finishContext, userID, accountID, mailboxes, keys, runID, progress, fn)
}

func (r *Runner) runReservedMailboxMaintenanceWithContext(ctx context.Context, finishContext func(), userID, accountID int64, mailboxes []string, keys []string, runID int64, progress store.SyncProgress, fn func(context.Context, int64, *store.SyncProgress) error) {
	status := "ok"
	errText := ""
	defer func() {
		if r.context().Err() != nil && status == "ok" && progress.MailboxesDone < progress.MailboxesTotal {
			status = "interrupted"
			errText = "Server stopped before this maintenance task finished."
		}
		if status == "ok" {
			progress.MailboxesDone = progress.MailboxesTotal
		}
		if err := r.Service.Store.FinishSyncRun(context.Background(), userID, runID, status, progress, errText); err != nil {
			log.Printf("finish mailbox maintenance user_id=%d run_id=%d: %v", userID, runID, err)
		}
		r.Service.notify(userID)
		r.releaseMailboxMaintenanceReservation(userID, accountID, mailboxes, keys)
		if status == "ok" {
			r.RefreshSenderStats(userID)
		}
		r.StartAttachmentIndex(userID)
	}()
	defer finishContext()
	r.setMailboxWorkActivitiesPhase(keys, "maintenance")
	if err := fn(ctx, runID, &progress); err != nil {
		if errors.Is(err, context.Canceled) && r.mailboxGenerationRecoveryPending(userID) {
			status = "interrupted"
			errText = "Mailbox maintenance yielded to mailbox generation recovery."
		} else {
			status = "failed"
			errText = err.Error()
			log.Printf("mailbox maintenance user_id=%d mailboxes=%s: %v", userID, strings.Join(mailboxes, ","), err)
		}
	}
}

func (r *Runner) releaseMailboxMaintenanceReservation(userID, accountID int64, mailboxes, keys []string) {
	reruns := r.releaseAccountMailboxReservations(userID, accountID, mailboxes, keys)
	r.refreshGenerationRecoveryGateForUser(r.context(), userID)
	r.startAccountMailboxReruns(userID, accountID, reruns)
}

func mailboxNamesForReservation(mailboxes []store.Mailbox) []string {
	names := make([]string, 0, len(mailboxes))
	for _, mailbox := range mailboxes {
		names = append(names, mailbox.Name)
	}
	return uniqueMailboxes(names)
}

func accountMaintenanceLabel(account store.MailAccount) string {
	if strings.TrimSpace(account.Label) != "" {
		return account.Label
	}
	if strings.TrimSpace(account.Email) != "" {
		return account.Email
	}
	return account.Host
}

// StartPriorityMailboxes records a pending rerun when the folder is already busy.
// The active job will launch one follow-up pass after releasing its reservation.
func (r *Runner) StartPriorityMailboxes(userID int64, mailboxes []string) bool {
	if r.context().Err() != nil {
		return false
	}
	mailboxes = uniqueMailboxes(mailboxes)
	if len(mailboxes) == 0 {
		return false
	}
	started := false
	for _, mailbox := range mailboxes {
		names := []string{mailbox}
		keys, reserved := r.reserveOrQueueMailboxes(userID, names)
		if !reserved {
			continue
		}
		started = true
		go func(names []string, keys []string) {
			r.runReservedMailboxes(userID, names, keys)
			r.refreshGenerationRecoveryGateForUser(r.context(), userID)
			r.RefreshSenderStats(userID)
			r.StartAttachmentIndex(userID)
		}(names, keys)
	}
	return started
}

// RefreshSenderStats rebuilds the precomputed best-match sender boosts after
// sync or local mailbox maintenance has changed message/read-state data.
func (r *Runner) RefreshSenderStats(userID int64) {
	if r == nil || r.Service == nil || r.Service.Store == nil || userID <= 0 {
		return
	}
	r.mu.Lock()
	if r.generationRecoveryGatedLocked(userID) || r.ordinaryMailboxSyncRunningLocked(userID) ||
		r.attachmentDone[userID] != nil ||
		r.senderStatsRunning[userID] {
		r.senderStatsPending[userID] = true
		r.mu.Unlock()
		return
	}
	r.senderStatsRunning[userID] = true
	r.startWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkSenderStats, userID), runnerWorkActivity{
		kind:   runnerWorkSenderStats,
		userID: userID,
	})
	done := make(chan struct{})
	r.senderStatsDone[userID] = done
	startEpoch := r.generationRecoveryEpoch[userID]
	timeout := r.senderStatsTimeout
	if timeout <= 0 {
		timeout = senderStatsRefreshTimeout
	}
	refreshCtx, cancel := context.WithTimeout(r.context(), timeout)
	r.senderStatsCancels[userID] = cancel
	delete(r.senderStatsPending, userID)
	r.mu.Unlock()

	err := r.refreshReadSenderStatsForUser(refreshCtx, userID)
	cancel()
	r.mu.Lock()
	delete(r.senderStatsRunning, userID)
	delete(r.senderStatsCancels, userID)
	r.finishWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkSenderStats, userID))
	delete(r.senderStatsDone, userID)
	if err != nil || r.generationRecoveryGatedLocked(userID) || r.generationRecoveryEpoch[userID] != startEpoch {
		r.senderStatsPending[userID] = true
	}
	rerun := err == nil && r.senderStatsPending[userID] && !r.generationRecoveryGatedLocked(userID) &&
		!r.ordinaryMailboxSyncRunningLocked(userID)
	resumeAttachments := err == nil && !r.senderStatsPending[userID] && r.attachmentResumeAfterStats[userID] &&
		!r.generationRecoveryGatedLocked(userID) && !r.ordinaryMailboxSyncRunningLocked(userID)
	r.mu.Unlock()
	close(done)
	if err != nil {
		log.Printf("refresh sender stats user_id=%d: %v", userID, err)
	}
	if rerun && r.context().Err() == nil {
		go r.RefreshSenderStats(userID)
	} else if resumeAttachments && r.context().Err() == nil {
		r.StartAttachmentIndex(userID)
	}
}

func (r *Runner) refreshReadSenderStatsForUser(ctx context.Context, userID int64) error {
	if r.refreshSenderStatsForUser != nil {
		return r.refreshSenderStatsForUser(ctx, userID)
	}
	return r.Service.Store.RefreshReadSenderStatsForUser(ctx, userID)
}

func (r *Runner) indexPendingAttachmentsForUser(ctx context.Context, userID int64, limit int) (int, error) {
	if r.indexAttachmentsForUser != nil {
		return r.indexAttachmentsForUser(ctx, userID, limit)
	}
	return r.Service.IndexPendingAttachmentsForUser(ctx, userID, limit)
}

func (r *Runner) classifyPendingCategoriesForUser(ctx context.Context, userID int64, limit int) (int, error) {
	if r.classifyCategoriesForUser != nil {
		return r.classifyCategoriesForUser(ctx, userID, limit)
	}
	return r.Service.ClassifyPendingCategoriesForUser(ctx, userID, limit)
}

func (r *Runner) scanPendingDeliveriesForUser(ctx context.Context, userID int64, limit int) (int, error) {
	if r.scanDeliveriesForUser != nil {
		return r.scanDeliveriesForUser(ctx, userID, limit)
	}
	return r.Service.ScanPendingDeliveriesForUser(ctx, userID, limit)
}

func (r *Runner) scanPendingInvoicesForUser(ctx context.Context, userID int64, limit int) (int, error) {
	if r.scanInvoicesForUser != nil {
		return r.scanInvoicesForUser(ctx, userID, limit)
	}
	return r.Service.ScanPendingInvoicesForUser(ctx, userID, limit)
}

func (r *Runner) scanPendingTravelForUser(ctx context.Context, userID int64, limit int) (int, error) {
	if r.scanTravelForUser != nil {
		return r.scanTravelForUser(ctx, userID, limit)
	}
	return r.Service.ScanPendingTravelForUser(ctx, userID, limit)
}

func (r *Runner) runMailboxes(userID int64, mailboxes []string) bool {
	if r.context().Err() != nil {
		return false
	}
	keys, ok := r.reserveMailboxes(userID, mailboxes)
	if !ok {
		return false
	}
	r.runReservedMailboxes(userID, mailboxes, keys)
	return true
}

// reserveMailboxes is the concurrency gate for user-level folder jobs. It claims
// a broad user/mailbox key and also checks account-qualified keys, because this
// job will sync the requested mailbox name across every account for the user.
func (r *Runner) reserveMailboxes(userID int64, mailboxes []string) ([]string, bool) {
	return r.reserveMailboxesWithinContext(nil, userID, mailboxes)
}

func (r *Runner) reserveMailboxesWithinContext(waitCtx context.Context, userID int64, mailboxes []string) ([]string, bool) {
	keys := mailboxKeys(userID, mailboxes)
	if !r.lockAfterExclusiveWritersWithin(waitCtx, userID) {
		return nil, false
	}
	defer r.mu.Unlock()
	if r.generationRecoveryGatedLocked(userID) {
		r.deferGenerationRecoveryMailboxesLocked(userID, mailboxes)
		return nil, false
	}
	for _, mailbox := range mailboxes {
		if r.mailboxReservedByAnyAccountLocked(userID, mailbox) {
			return nil, false
		}
	}
	for _, key := range keys {
		r.mailboxRunning[key] = true
	}
	r.startMailboxWorkActivitiesLocked(userID, 0, mailboxes, keys, runnerWorkMailboxSync)
	r.pauseAttachmentIndexLocked(userID)
	return keys, true
}

func (r *Runner) reserveAccountMailboxes(userID, accountID int64, mailboxes []string) ([]string, bool) {
	keys := accountMailboxKeys(userID, accountID, mailboxes)
	if !r.lockAfterExclusiveWriters(userID) {
		return nil, false
	}
	defer r.mu.Unlock()
	// An account-wide pass already owns this tenant's sync plan. Let it finish
	// instead of starting a competing INBOX poll for another account: they share
	// the same per-user SQLite writer even though their IMAP servers differ.
	if r.autoRunning[userID] {
		return nil, false
	}
	if r.generationRecoveryAccountMailboxesGatedLocked(userID, accountID, mailboxes) {
		r.deferGenerationRecoveryAccountMailboxesLocked(userID, accountID, mailboxes)
		return nil, false
	}
	for _, mailbox := range mailboxes {
		if r.accountMailboxReservedLocked(userID, accountID, mailbox) {
			return nil, false
		}
	}
	for _, key := range keys {
		r.mailboxRunning[key] = true
	}
	r.startMailboxWorkActivitiesLocked(userID, accountID, mailboxes, keys, runnerWorkMailboxSync)
	r.clearDeferredGenerationRecoveryAccountMailboxesLocked(userID, accountID, mailboxes)
	r.pauseAttachmentIndexLocked(userID)
	return keys, true
}

func (r *Runner) reserveAccountMailboxesForMaintenance(userID, accountID int64, mailboxes []string, searchOnly bool) ([]string, bool) {
	keys := accountMailboxKeys(userID, accountID, mailboxes)
	if !r.lockAfterExclusiveWriters(userID) {
		return nil, false
	}
	defer r.mu.Unlock()
	if r.generationRecoveryGatedLocked(userID) {
		return nil, false
	}
	for _, mailbox := range mailboxes {
		if r.accountMailboxReservedLocked(userID, accountID, mailbox) {
			return nil, false
		}
	}
	for _, key := range keys {
		r.mailboxRunning[key] = true
	}
	kind := runnerWorkMailboxMaintenance
	if searchOnly {
		kind = runnerWorkMailboxSearchMaintenance
	}
	r.startMailboxWorkActivitiesLocked(userID, accountID, mailboxes, keys, kind)
	r.pauseAttachmentIndexLocked(userID)
	return keys, true
}

func (r *Runner) reserveOrQueueMailboxes(userID int64, mailboxes []string) ([]string, bool) {
	keys := mailboxKeys(userID, mailboxes)
	if !r.lockAfterSenderStats(userID) {
		return nil, false
	}
	defer r.mu.Unlock()
	if r.generationRecoveryGatedLocked(userID) {
		r.deferGenerationRecoveryMailboxesLocked(userID, mailboxes)
		return nil, false
	}
	if r.foregroundRunning[userID] > 0 {
		r.deferForegroundMailboxesLocked(userID, mailboxes)
		return nil, false
	}
	for _, mailbox := range mailboxes {
		if !r.mailboxReservedByAnyAccountLocked(userID, mailbox) {
			continue
		}
		for _, key := range keys {
			r.mailboxPending[key] = true
		}
		return nil, false
	}
	for _, key := range keys {
		r.mailboxRunning[key] = true
	}
	r.startMailboxWorkActivitiesLocked(userID, 0, mailboxes, keys, runnerWorkMailboxSync)
	r.pauseAttachmentIndexLocked(userID)
	return keys, true
}

func (r *Runner) reserveOrQueueAccountMailboxes(userID, accountID int64, mailboxes []string) ([]string, bool) {
	keys := accountMailboxKeys(userID, accountID, mailboxes)
	if !r.lockAfterSenderStats(userID) {
		return nil, false
	}
	defer r.mu.Unlock()
	if r.autoRunning[userID] {
		r.deferAutoAccountMailboxesLocked(userID, accountID, mailboxes)
		return nil, false
	}
	if r.generationRecoveryAccountMailboxesGatedLocked(userID, accountID, mailboxes) {
		r.deferGenerationRecoveryAccountMailboxesLocked(userID, accountID, mailboxes)
		return nil, false
	}
	if r.foregroundRunning[userID] > 0 {
		r.deferForegroundAccountMailboxesLocked(userID, accountID, mailboxes)
		return nil, false
	}
	for _, mailbox := range mailboxes {
		if !r.accountMailboxReservedLocked(userID, accountID, mailbox) {
			continue
		}
		if r.accountMailboxPending == nil {
			r.accountMailboxPending = map[string]bool{}
		}
		for _, key := range keys {
			r.accountMailboxPending[key] = true
		}
		return nil, false
	}
	for _, key := range keys {
		r.mailboxRunning[key] = true
	}
	r.startMailboxWorkActivitiesLocked(userID, accountID, mailboxes, keys, runnerWorkMailboxSync)
	r.clearDeferredGenerationRecoveryAccountMailboxesLocked(userID, accountID, mailboxes)
	r.pauseAttachmentIndexLocked(userID)
	return keys, true
}

func (r *Runner) markPending(userID int64, mailboxes []string) {
	keys := mailboxKeys(userID, mailboxes)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range keys {
		r.mailboxPending[key] = true
	}
}

// mailboxTurnBudgetKey names the one folder a turn's outcome can be attributed
// to. A job that reserved several folders shares one timeout, so a pause cannot
// say which folder needed it and a clean finish cannot say which folder is done.
// Those jobs leave the earned budgets alone: their reruns are reserved per
// folder, so the follow-up turns account for themselves.
func mailboxTurnBudgetKey(keys []string) (string, bool) {
	if len(keys) != 1 {
		return "", false
	}
	return keys[0], true
}

// mailboxTurnTimeout applies the escalated budget a folder earned by pausing on
// an earlier turn. A folder that keeps up with its freshness timeout never has
// an entry and keeps the short turn.
func (r *Runner) mailboxTurnTimeout(keys []string, base time.Duration) time.Duration {
	key, ok := mailboxTurnBudgetKey(keys)
	if !ok {
		return base
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if earned := r.mailboxTurnBudgets[key]; earned > base {
		return earned
	}
	return base
}

// escalateMailboxTurnBudget doubles the next turn for a folder that mirrored
// what it could and still had history left, up to maxMailboxSyncTurnTimeout.
func (r *Runner) escalateMailboxTurnBudget(keys []string, spent time.Duration) {
	key, ok := mailboxTurnBudgetKey(keys)
	if !ok || spent <= 0 {
		return
	}
	next := spent * 2
	if next > maxMailboxSyncTurnTimeout {
		next = maxMailboxSyncTurnTimeout
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.mailboxTurnBudgets == nil {
		r.mailboxTurnBudgets = map[string]time.Duration{}
	}
	if next > r.mailboxTurnBudgets[key] {
		r.mailboxTurnBudgets[key] = next
	}
}

// clearMailboxTurnBudget returns a folder to its freshness timeout once a turn
// ends without asking for more time - including a turn that never got to run -
// which also keeps the map from retaining folders that are done.
func (r *Runner) clearMailboxTurnBudget(keys []string) {
	key, ok := mailboxTurnBudgetKey(keys)
	if !ok {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.mailboxTurnBudgets, key)
}

func (r *Runner) markAccountMailboxesPending(userID, accountID int64, mailboxes []string) {
	keys := accountMailboxKeys(userID, accountID, mailboxes)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accountMailboxPending == nil {
		r.accountMailboxPending = map[string]bool{}
	}
	for _, key := range keys {
		r.accountMailboxPending[key] = true
	}
}

func (r *Runner) deferForegroundMailboxesLocked(userID int64, mailboxes []string) {
	if r.foregroundDeferredBoxes == nil {
		r.foregroundDeferredBoxes = map[int64]map[string]string{}
	}
	if r.foregroundDeferredBoxes[userID] == nil {
		r.foregroundDeferredBoxes[userID] = map[string]string{}
	}
	for _, mailbox := range uniqueMailboxes(mailboxes) {
		r.foregroundDeferredBoxes[userID][strings.ToLower(mailbox)] = mailbox
	}
}

func (r *Runner) deferForegroundAccountMailboxesLocked(userID, accountID int64, mailboxes []string) {
	if r.foregroundDeferredAccts == nil {
		r.foregroundDeferredAccts = map[int64]map[string]deferredAccountMailbox{}
	}
	if r.foregroundDeferredAccts[userID] == nil {
		r.foregroundDeferredAccts[userID] = map[string]deferredAccountMailbox{}
	}
	for _, mailbox := range uniqueMailboxes(mailboxes) {
		key := accountMailboxKey(userID, accountID, mailbox)
		r.foregroundDeferredAccts[userID][key] = deferredAccountMailbox{accountID: accountID, mailbox: mailbox}
	}
}

func (r *Runner) deferAutoAccountMailboxesLocked(userID, accountID int64, mailboxes []string) {
	if r.autoDeferredAccts == nil {
		r.autoDeferredAccts = map[int64]map[string]deferredAccountMailbox{}
	}
	if r.autoDeferredAccts[userID] == nil {
		r.autoDeferredAccts[userID] = map[string]deferredAccountMailbox{}
	}
	for _, mailbox := range uniqueMailboxes(mailboxes) {
		key := accountMailboxKey(userID, accountID, mailbox)
		r.autoDeferredAccts[userID][key] = deferredAccountMailbox{accountID: accountID, mailbox: mailbox}
	}
}

func (r *Runner) takeAutoDeferredAccountMailboxesLocked(userID int64) []deferredAccountMailbox {
	deferred := r.autoDeferredAccts[userID]
	out := make([]deferredAccountMailbox, 0, len(deferred))
	for _, request := range deferred {
		out = append(out, request)
	}
	delete(r.autoDeferredAccts, userID)
	return out
}

func (r *Runner) takeForegroundReplayLocked(userID int64) generationRecoveryReplay {
	replay := generationRecoveryReplay{userID: userID, auto: r.foregroundDeferredAuto[userID]}
	for _, mailbox := range r.foregroundDeferredBoxes[userID] {
		replay.mailboxes = append(replay.mailboxes, mailbox)
	}
	for _, request := range r.foregroundDeferredAccts[userID] {
		replay.accountMailboxes = append(replay.accountMailboxes, request)
	}
	delete(r.foregroundDeferredBoxes, userID)
	delete(r.foregroundDeferredAccts, userID)
	delete(r.foregroundDeferredAuto, userID)
	return r.coalesceGenerationRecoveryReplay(replay)
}

// runReservedMailboxes performs the already-reserved sync and then checks for
// priority reruns that arrived while it was busy.
func (r *Runner) runReservedMailboxes(userID int64, mailboxes []string, keys []string) error {
	defer func() {
		r.mu.Lock()
		var rerun []string
		accountReruns := map[int64][]string{}
		seen := map[string]bool{}
		for i, key := range keys {
			delete(r.mailboxRunning, key)
			r.finishWorkActivityLocked(runnerMailboxWorkActivityKey(key))
			if r.mailboxPending[key] {
				delete(r.mailboxPending, key)
				name := mailboxes[i]
				lower := strings.ToLower(strings.TrimSpace(name))
				if lower != "" && !seen[lower] {
					seen[lower] = true
					rerun = append(rerun, name)
				}
				r.takeAccountPendingForMailboxLocked(userID, name)
				continue
			}
			name := mailboxes[i]
			for accountID := range r.takeAccountPendingForMailboxLocked(userID, name) {
				accountReruns[accountID] = append(accountReruns[accountID], name)
			}
		}
		r.mu.Unlock()
		if len(rerun) > 0 && r.context().Err() == nil {
			r.StartPriorityMailboxes(userID, rerun)
		}
		for accountID, names := range accountReruns {
			if r.context().Err() != nil {
				break
			}
			r.QueueAccountMailboxes(userID, accountID, names)
		}
	}()
	ctx, finishContext := r.ordinaryMailboxContext(userID, keys, false)
	defer finishContext()
	timeout := ordinaryMailboxSyncTurnTimeout
	if generationRecoveryInboxBypassAllowed(mailboxes) {
		timeout = r.liveInboxSyncTimeout
		if timeout <= 0 {
			timeout = liveInboxSyncTurnTimeout
		}
	}
	timeout = r.mailboxTurnTimeout(keys, timeout)
	// Only a paused turn keeps its folder on a longer budget. Every other way out
	// of this turn, including one that never reaches the sync, hands the folder
	// back to its freshness timeout.
	turnPaused := false
	defer func() {
		if turnPaused {
			r.escalateMailboxTurnBudget(keys, timeout)
			return
		}
		r.clearMailboxTurnBudget(keys)
	}()
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	ctx = withSyncTurnBudget(ctx)
	r.setMailboxWorkActivitiesPhase(keys, "waiting_attachment")
	if err := r.waitForAttachmentIndex(ctx, userID); err != nil {
		return err
	}
	r.setMailboxWorkActivitiesPhase(keys, "syncing")
	diagnostics := newSyncRunDiagnostics()
	if _, err := r.Service.syncUserWithOptions(ctx, userID, mailboxes, syncAccountOptions{
		deferMaintenance: func() bool { return r.mailboxGenerationRecoveryPending(userID) },
		runDiagnostics:   diagnostics,
		onRunStarted:     func(runID int64) { r.registerSyncRunControl(userID, runID, keys, diagnostics) },
		onRunFinished:    r.unregisterSyncRunControl,
	}); err != nil {
		if errors.Is(err, ErrSyncTurnPaused) {
			// The folder still has remote history to mirror. Give the follow-up turn
			// more time and queue it through the reservation this job is about to
			// release, so a large backfill continues immediately instead of waiting
			// for the next poll.
			turnPaused = true
			r.markPending(userID, mailboxes)
			return nil
		}
		log.Printf("sync user_id=%d mailboxes=%s: %v", userID, strings.Join(mailboxes, ","), err)
		return err
	}
	return nil
}

func (r *Runner) takeAccountPendingForMailboxLocked(userID int64, mailbox string) map[int64]bool {
	out := map[int64]bool{}
	mailbox = strings.ToLower(strings.TrimSpace(mailbox))
	for key := range r.accountMailboxPending {
		pendingUserID, accountID, pendingMailbox, ok := parseAccountMailboxKey(key)
		if !ok || pendingUserID != userID || pendingMailbox != mailbox {
			continue
		}
		delete(r.accountMailboxPending, key)
		out[accountID] = true
	}
	return out
}

func (r *Runner) runReservedAccountMailboxes(userID, accountID int64, mailboxes []string, keys []string) error {
	defer func() {
		r.startAccountMailboxReruns(userID, accountID, r.releaseAccountMailboxReservations(userID, accountID, mailboxes, keys))
	}()
	ctx, finishContext := r.ordinaryMailboxContext(userID, keys,
		generationRecoveryInboxBypassAllowed(mailboxes))
	defer finishContext()
	timeout := ordinaryMailboxSyncTurnTimeout
	if generationRecoveryInboxBypassAllowed(mailboxes) {
		timeout = r.liveInboxSyncTimeout
		if timeout <= 0 {
			timeout = liveInboxSyncTurnTimeout
		}
	}
	timeout = r.mailboxTurnTimeout(keys, timeout)
	turnPaused := false
	defer func() {
		if turnPaused {
			r.escalateMailboxTurnBudget(keys, timeout)
			return
		}
		r.clearMailboxTurnBudget(keys)
	}()
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, timeout)
	defer cancel()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	ctx = withSyncTurnBudget(ctx)
	r.setMailboxWorkActivitiesPhase(keys, "waiting_attachment")
	if err := r.waitForAttachmentIndex(ctx, userID); err != nil {
		return err
	}
	r.setMailboxWorkActivitiesPhase(keys, "syncing")
	r.mu.Lock()
	deferPendingFlags := r.generationRecoveryGatedLocked(userID) || r.generationRecoveryRuns[userID]
	r.mu.Unlock()
	diagnostics := newSyncRunDiagnostics()
	if _, err := r.Service.syncUserAccountMailboxes(ctx, userID, accountID, mailboxes,
		syncAccountOptions{
			deferPendingFlags: deferPendingFlags,
			deferMaintenance:  func() bool { return r.mailboxGenerationRecoveryPending(userID) },
			runDiagnostics:    diagnostics,
			onRunStarted:      func(runID int64) { r.registerSyncRunControl(userID, runID, keys, diagnostics) },
			onRunFinished:     r.unregisterSyncRunControl,
		}); err != nil {
		if errors.Is(err, ErrSyncTurnPaused) {
			// Resume this account's folder right after the reservation is released
			// instead of reporting a failure: the UID checkpoint is durable and a
			// large backfill needs many bounded turns, each longer than the last.
			turnPaused = true
			r.markAccountMailboxesPending(userID, accountID, mailboxes)
			return nil
		}
		log.Printf("sync user_id=%d account_id=%d mailboxes=%s: %v", userID, accountID, strings.Join(mailboxes, ","), err)
		return err
	}
	return nil
}

type accountMailboxReruns struct {
	global  []string
	account []string
}

func (r *Runner) releaseAccountMailboxReservations(userID, accountID int64, mailboxes []string, keys []string) accountMailboxReruns {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range keys {
		delete(r.mailboxRunning, key)
	}
	r.finishMailboxWorkActivitiesLocked(keys)
	var reruns accountMailboxReruns
	seenGlobal := map[string]bool{}
	seenAccount := map[string]bool{}
	for _, mailbox := range mailboxes {
		name := strings.TrimSpace(mailbox)
		lower := strings.ToLower(name)
		if lower == "" {
			continue
		}
		globalKey := mailboxKey(userID, name)
		accountKey := accountMailboxKey(userID, accountID, name)
		if r.mailboxPending[globalKey] {
			delete(r.mailboxPending, globalKey)
			delete(r.accountMailboxPending, accountKey)
			if !seenGlobal[lower] {
				seenGlobal[lower] = true
				reruns.global = append(reruns.global, name)
			}
			continue
		}
		if r.accountMailboxPending[accountKey] {
			delete(r.accountMailboxPending, accountKey)
			if !seenAccount[lower] {
				seenAccount[lower] = true
				reruns.account = append(reruns.account, name)
			}
		}
	}
	return reruns
}

func (r *Runner) startAccountMailboxReruns(userID, accountID int64, reruns accountMailboxReruns) {
	if r.context().Err() != nil {
		return
	}
	if len(reruns.global) > 0 {
		r.StartPriorityMailboxes(userID, reruns.global)
	}
	if len(reruns.account) > 0 {
		r.QueueAccountMailboxes(userID, accountID, reruns.account)
	}
}

const attachmentIndexBatchSize = 25

// BeginForegroundOperation asks resumable background writers to checkpoint
// while a direct user operation, such as send or move, changes remote and local
// mail state. The returned function is idempotent and replays interrupted work
// when the user is otherwise idle. Explicit maintenance is allowed to finish,
// except search-only rebuilds, which converge with concurrent foreground work
// and therefore do not block it.
func (r *Runner) BeginForegroundOperation(ctx context.Context, userID int64) (func(), error) {
	if r == nil || userID <= 0 {
		return func() {}, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var attachmentDone, senderStatsDone <-chan struct{}
	for {
		r.mu.Lock()
		if r.foregroundRunning[userID] == 0 {
			r.foregroundRunning[userID] = 1
			r.startWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkForeground, userID), runnerWorkActivity{
				kind:   runnerWorkForeground,
				userID: userID,
			})
			if r.foregroundDone == nil {
				r.foregroundDone = map[int64]chan struct{}{}
			}
			r.foregroundDone[userID] = make(chan struct{})
			attachmentDone = r.attachmentDone[userID]
			senderStatsDone = r.senderStatsDone[userID]
			r.preemptResumableWorkForForegroundLocked(userID)
			r.mu.Unlock()
			break
		}
		done := r.foregroundDone[userID]
		r.mu.Unlock()
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return func() {}, ctx.Err()
		}
	}

	var once sync.Once
	finish := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.foregroundRunning, userID)
			r.finishWorkActivityLocked(runnerUserWorkActivityKey(runnerWorkForeground, userID))
			done := r.foregroundDone[userID]
			delete(r.foregroundDone, userID)
			replay := r.takeForegroundReplayLocked(userID)
			// A foreground turn pauses derived workers but does not itself prove
			// that local mail changed. Resume work requested or interrupted while
			// the turn was held; the queued mailbox refresh will schedule fresh
			// derived maintenance after it mirrors an actual remote change.
			replay.senderStats = r.senderStatsPending[userID]
			replay.attachments = r.attachmentPending[userID]
			r.mu.Unlock()
			r.refreshGenerationRecoveryGateForUser(r.context(), userID)
			r.wakeMailboxGenerationRebuildRecovery()
			// Schedule plugin-requested destination refreshes before waking the
			// next foreground holder. The new holder will then wait for the
			// reserved mailbox job instead of repeatedly starving it.
			r.scheduleGenerationRecoveryWorkOutsideGate(replay)
			if done != nil {
				close(done)
			}
		})
	}
	if err := r.waitForForegroundYield(ctx, userID, attachmentDone, senderStatsDone); err != nil {
		// Return to the caller promptly, but retain the foreground barrier until
		// canceled workers have checkpointed and handed their replay state back.
		// Releasing it immediately can consume an incomplete replay and strand
		// the remainder when an acquisition timeout races worker cleanup.
		go func() {
			// Bounded, because this is the wait that strands the barrier. The
			// caller has already given up; if the workers never hand their
			// replay state back, holding the barrier for them costs the tenant
			// every sync and every maintenance job from here on, which is worse
			// than consuming an incomplete replay.
			budget := r.barrierWait()
			releaseCtx, cancel := context.WithTimeout(r.context(), budget)
			defer cancel()
			if yieldErr := r.waitForForegroundYield(releaseCtx, userID, attachmentDone, senderStatsDone); yieldErr != nil {
				log.Printf("foreground barrier force-released user_id=%d waited=%s error_type=%T",
					userID, budget, yieldErr)
			}
			finish()
		}()
		return func() {}, err
	}
	return finish, nil
}

func (r *Runner) waitForForegroundYield(ctx context.Context, userID int64, maintenanceDone ...<-chan struct{}) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for _, done := range maintenanceDone {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// The poll interval grows toward a cap: a worker that yields quickly is
	// seen quickly, while a long wait — a plugin's 90-second acquire budget —
	// no longer spends thousands of passes over the runner's mutex.
	delay := 10 * time.Millisecond
	const maxForegroundYieldPoll = 250 * time.Millisecond
	for {
		r.mu.Lock()
		// A recovery turn can install its cancellation after reserving its
		// mailbox. Reissue preemption while waiting to close that small race.
		r.preemptResumableWorkForForegroundLocked(userID)
		mailboxWriterRunning := r.mailboxWriterRunningLocked(userID)
		r.mu.Unlock()
		if !mailboxWriterRunning {
			return ctx.Err()
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return ctx.Err()
		case <-timer.C:
		}
		if delay < maxForegroundYieldPoll {
			delay *= 2
			if delay > maxForegroundYieldPoll {
				delay = maxForegroundYieldPoll
			}
		}
	}
}

// StartAttachmentIndex runs after message sync so newly fetched raw .eml data can
// be mined for attachment text and then discarded according to retention rules.
// It yields to mailbox jobs and explicit user operations, then drains small
// batches while the user remains idle.
func (r *Runner) StartAttachmentIndex(userID int64) bool {
	if r == nil || r.Service == nil || r.Service.Store == nil || userID <= 0 || r.context().Err() != nil {
		return false
	}
	now := time.Now()
	r.Service.releaseDueAttachmentIndexWakes(userID, now)
	if _, blocked := r.Service.attachmentIndexContinuationBlocked(userID, now); blocked {
		r.mu.Lock()
		r.attachmentPending[userID] = true
		r.mu.Unlock()
		r.scheduleNextAttachmentIndexRetry(userID)
		return false
	}
	key := mailboxKey(userID, "__attachments__")
	r.mu.Lock()
	if r.senderStatsRunning[userID] {
		r.attachmentPending[userID] = true
		r.attachmentResumeAfterStats[userID] = true
		r.mu.Unlock()
		return false
	}
	if r.userForegroundRunningLocked(userID) || r.mailboxRunning[key] {
		r.attachmentPending[userID] = true
		r.mu.Unlock()
		return false
	}
	r.cancelAttachmentRetryTimerLocked(userID)
	ctx, cancel := context.WithCancel(r.context())
	done := make(chan struct{})
	r.mailboxRunning[key] = true
	r.startMailboxWorkActivitiesLocked(userID, 0, []string{"__attachments__"}, []string{key}, runnerWorkAttachmentIndex)
	r.attachmentCancels[userID] = cancel
	r.attachmentDone[userID] = done
	delete(r.attachmentPending, userID)
	delete(r.attachmentResumeAfterStats, userID)
	r.mu.Unlock()

	go func() {
		drainMore := false
		indexFailed := false
		// Classification changes what the category lists hold, so the browser
		// has to be told. Telling it per batch would rebuild every connected
		// tab's chrome hundreds of times during a first backfill, so the
		// announcement waits until this drain has nothing left to do.
		categorizedAny := false
		defer func() {
			r.mu.Lock()
			delete(r.mailboxRunning, key)
			r.finishWorkActivityLocked(runnerMailboxWorkActivityKey(key))
			delete(r.attachmentCancels, userID)
			delete(r.attachmentDone, userID)
			if drainMore || indexFailed {
				r.attachmentPending[userID] = true
			}
			handoffSenderStats := r.senderStatsPending[userID]
			if handoffSenderStats && r.attachmentPending[userID] && !indexFailed {
				r.attachmentResumeAfterStats[userID] = true
			}
			restart := r.attachmentPending[userID] && !indexFailed && !handoffSenderStats &&
				!r.senderStatsRunning[userID] && !r.userForegroundRunningLocked(userID)
			// Work this turn could not finish and nothing else is going to pick
			// up. A failed turn schedules no retry of its own, and a turn that
			// yielded to a foreground job is only resumed if that job remembers
			// to, so without a timer here the leftovers -- unindexed
			// attachments, unclassified messages -- wait for the next sync that
			// happens to come along. On an idle mailbox that is never.
			stranded := r.attachmentPending[userID] && !restart && !handoffSenderStats &&
				!r.attachmentResumeAfterStats[userID]
			r.mu.Unlock()
			close(done)
			r.refreshGenerationRecoveryGateForUser(r.context(), userID)
			r.wakeMailboxGenerationRebuildRecovery()
			if !indexFailed {
				r.scheduleNextAttachmentIndexRetry(userID)
			}
			if stranded && r.context().Err() == nil {
				// The stranded fallback is a ceiling, not a replacement: a
				// per-message cooldown or continuation wake that is already
				// due sooner keeps its earlier slot.
				retryAt := time.Now().Add(attachmentIndexStrandedRetryDelay)
				if wake, ok := r.Service.nextAttachmentIndexWake(userID); ok && wake.Before(retryAt) {
					retryAt = wake
				}
				r.scheduleAttachmentIndexRetry(userID, retryAt)
			}
			if categorizedAny && !drainMore && r.context().Err() == nil {
				r.Service.notify(userID)
			}
			if handoffSenderStats && r.context().Err() == nil {
				r.RefreshSenderStats(userID)
			} else if restart {
				r.StartAttachmentIndex(userID)
			}
		}()
		n, err := r.indexPendingAttachmentsForUser(ctx, userID, attachmentIndexBatchSize)
		if err != nil {
			indexFailed = true
			if ctx.Err() == nil {
				log.Printf("attachment index user_id=%d: %v", userID, err)
			}
		} else {
			drainMore = n == attachmentIndexBatchSize
			if n > 0 {
				log.Printf("attachment index user_id=%d processed=%d", userID, n)
			}
		}
		// Category classification rides the same turn: it reads stored raw
		// messages just as attachment indexing does, so it inherits the
		// yielding, cancellation, and retry scheduling already built around
		// this worker instead of competing with it for the user's database.
		// It runs even when attachment indexing just failed, because the two
		// read the same blobs for unrelated reasons: one message this tenant
		// can never index must not leave every category list permanently empty.
		if ctx.Err() != nil {
			return
		}
		categorized, err := r.classifyPendingCategoriesForUser(ctx, userID, store.CategoryBackfillLimit)
		if err != nil {
			indexFailed = true
			if ctx.Err() == nil {
				log.Printf("category backfill user_id=%d: %v", userID, err)
			}
			return
		}
		if categorized > 0 {
			log.Printf("category backfill user_id=%d classified=%d", userID, categorized)
			categorizedAny = true
		}
		drainMore = drainMore || categorized == store.CategoryBackfillLimit
		// The parcel backfill rides the same turn for the same reason the
		// category one does: it opens the stored messages this worker is
		// already reading, so it inherits the yielding and cancellation built
		// around it instead of competing for the tenant's database.
		if ctx.Err() != nil {
			return
		}
		scanned, err := r.scanPendingDeliveriesForUser(ctx, userID, store.DeliveryBackfillLimit)
		if err != nil {
			indexFailed = true
			if ctx.Err() == nil {
				log.Printf("delivery backfill user_id=%d: %v", userID, err)
			}
			return
		}
		if scanned > 0 {
			log.Printf("delivery backfill user_id=%d scanned=%d", userID, scanned)
			// The header badge and the parcel list are chrome, so a pass that
			// found something has to reach the open tabs the same way a newly
			// filed category does.
			categorizedAny = true
		}
		drainMore = drainMore || scanned == store.DeliveryBackfillLimit
		// The invoice backfill rides the same turn again, and is last because
		// it is the most expensive of the three: it opens attachment bodies and
		// runs a text extractor over the PDFs. Running it behind the category
		// pass is also what makes it cheap to select for -- it reads only what
		// that pass has already filed as paperwork.
		if ctx.Err() != nil {
			return
		}
		billed, err := r.scanPendingInvoicesForUser(ctx, userID, store.InvoiceBackfillLimit)
		if err != nil {
			indexFailed = true
			if ctx.Err() == nil {
				log.Printf("invoice backfill user_id=%d: %v", userID, err)
			}
			return
		}
		if billed > 0 {
			log.Printf("invoice backfill user_id=%d scanned=%d", userID, billed)
			// The header badge and the invoice list are chrome, so a pass that
			// found something has to reach the open tabs the same way a newly
			// filed category does.
			categorizedAny = true
		}
		drainMore = drainMore || billed == store.InvoiceBackfillLimit
		// The ticket backfill rides the same turn, last, for the invoice pass's
		// reason: it opens attachment bodies.
		if ctx.Err() != nil {
			return
		}
		travelled, err := r.scanPendingTravelForUser(ctx, userID, store.TravelBackfillLimit)
		if err != nil {
			indexFailed = true
			if ctx.Err() == nil {
				log.Printf("travel backfill user_id=%d: %v", userID, err)
			}
			return
		}
		if travelled > 0 {
			log.Printf("travel backfill user_id=%d scanned=%d", userID, travelled)
			// The header chip and the trip list are chrome.
			categorizedAny = true
		}
		drainMore = drainMore || travelled == store.TravelBackfillLimit
	}()
	return true
}

func (r *Runner) pauseAttachmentIndexLocked(userID int64) {
	if cancel := r.attachmentCancels[userID]; cancel != nil {
		r.attachmentPending[userID] = true
		cancel()
	}
}

// waitForAttachmentIndex is called only after the caller has reserved ordinary
// mailbox work (or set autoRunning), so no replacement attachment worker can
// start between this snapshot and the wait. Cancellation can interrupt remote
// fetches, but a worker may still be finishing SQLite metadata or a Bleve batch.
func (r *Runner) waitForAttachmentIndex(ctx context.Context, userID int64) error {
	if r == nil {
		return nil
	}
	if ctx == nil {
		ctx = r.context()
	}
	r.mu.Lock()
	done := r.attachmentDone[userID]
	r.mu.Unlock()
	if done == nil {
		return ctx.Err()
	}
	timeout := r.attachmentYieldTimeout
	if timeout <= 0 {
		timeout = attachmentIndexYieldTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		// The worker has already received cancellation. Any later SQLite or
		// search-index operation receives that canceled context, while any
		// uncancellable parsing still in flight only computes derived data.
		log.Printf("attachment index user_id=%d did not yield after %s; continuing foreground sync", userID, timeout)
		return nil
	}
}

func (r *Runner) userForegroundRunningLocked(userID int64) bool {
	if r.generationRecoveryGatedLocked(userID) || r.autoRunning[userID] || r.foregroundRunning[userID] > 0 {
		return true
	}
	prefix := fmt.Sprintf("%d:", userID)
	attachmentKey := mailboxKey(userID, "__attachments__")
	for key := range r.mailboxRunning {
		if key != attachmentKey && strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// IsRunning reports foreground sync activity for the user, excluding the private
// attachment-index sentinel so the chrome does not look stuck after mail fetches.
func (r *Runner) IsRunning(userID int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.autoRunning[userID] || r.foregroundRunning[userID] > 0 {
		return true
	}
	prefix := fmt.Sprintf("%d:", userID)
	for key := range r.mailboxRunning {
		if key == mailboxKey(userID, "__attachments__") {
			continue
		}
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// IsMailboxRunning reports whether any user-level or account-qualified mailbox
// sync reservation is active for this folder name.
func (r *Runner) IsMailboxRunning(userID int64, mailbox string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mailboxReservedByAnyAccountLocked(userID, mailbox)
}

// IsAccountMailboxRunning reports whether a broad user-level reservation or the
// exact account/mailbox reservation is active.
func (r *Runner) IsAccountMailboxRunning(userID, accountID int64, mailbox string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accountMailboxReservedLocked(userID, accountID, mailbox)
}

// AccountMailboxBlockReason describes why an account-qualified mailbox request
// was declined. Poll/IDLE logs use this after StartAccountMailboxes returns false
// so a tenant-wide recovery gate is not mislabeled as two stuck Inbox jobs.
func (r *Runner) AccountMailboxBlockReason(userID, accountID int64, mailbox string) string {
	if r == nil {
		return "sync runner is unavailable"
	}
	if err := r.context().Err(); err != nil {
		return "sync runner is stopping"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if activity, ok := r.generationRecoveryActive[userID]; ok {
		if activity.accountID == accountID &&
			strings.EqualFold(strings.TrimSpace(activity.mailbox), strings.TrimSpace(mailbox)) {
			elapsed := time.Since(activity.startedAt).Round(time.Second)
			if elapsed < 0 {
				elapsed = 0
			}
			reason := fmt.Sprintf("mailbox generation recovery active account_id=%d mailbox=%q elapsed=%s",
				activity.accountID, activity.mailbox, elapsed)
			if activity.diagnostics != nil {
				reason += " " + activity.diagnostics.snapshot().status(time.Now())
			}
			return reason
		}
		if !generationRecoveryInboxBypassAllowed([]string{mailbox}) {
			return "mailbox generation recovery active; unrelated folder sync is serialized"
		}
		if r.generationRecoveryOrdinaryWriterRunningLocked(userID) {
			return "mailbox generation recovery active; another live Inbox sync is already running"
		}
	}
	if r.generationRecoveryReplay[userID] {
		if !generationRecoveryInboxBypassAllowed([]string{mailbox}) {
			return "mailbox generation recovery replay active; unrelated folder sync is serialized"
		}
		if r.generationRecoveryOrdinaryWriterRunningLocked(userID) {
			return "mailbox generation recovery replay active; another mailbox sync is already running"
		}
	}
	if r.generationRecoveryUsers[userID] {
		if !r.generationRecoveryKnown[userID] {
			return "mailbox generation recovery pending account scan"
		}
		if targets, known := r.generationRecoveryTargets[userID]; known &&
			targets[accountMailboxKey(userID, accountID, mailbox)] {
			return "mailbox generation recovery pending for this folder"
		}
		if _, known := r.generationRecoveryTargets[userID]; !known && r.generationRecoveryAccounts[userID][accountID] {
			return "mailbox generation recovery pending for this account"
		}
		if !generationRecoveryInboxBypassAllowed([]string{mailbox}) {
			return "mailbox generation recovery pending; unrelated folder sync is serialized"
		}
		if r.generationRecoveryOrdinaryWriterRunningLocked(userID) {
			return "mailbox generation recovery pending; another live Inbox sync is already running"
		}
	}
	if r.accountMailboxReservedLocked(userID, accountID, mailbox) {
		return "mailbox sync already running"
	}
	if r.autoRunning[userID] {
		return "account-wide sync already running"
	}
	if r.foregroundRunning[userID] > 0 {
		return "foreground mail operation active"
	}
	return "sync request was not started"
}

func uniqueMailboxes(mailboxes []string) []string {
	out := make([]string, 0, len(mailboxes))
	seen := map[string]bool{}
	for _, mailbox := range mailboxes {
		name := strings.TrimSpace(mailbox)
		key := strings.ToLower(name)
		if name != "" && !seen[key] {
			seen[key] = true
			out = append(out, name)
		}
	}
	return out
}

// AccountSearchRebuildBlockReason explains why an account-wide search rebuild
// could not be reserved, in the words the operator who pressed the button needs
// to decide what to do next. The rebuild claims every search-visible folder at
// once, so one busy folder refuses the whole account — and a tenant-wide
// recovery gate refuses it with nothing running at all. Answering all of those
// with "a sync is already running" sends an operator to Activity to look for
// work that is not there.
//
// Each answer carries its own next step rather than leaving the caller to
// append one, because the step differs: work that is listed in Activity is
// waited out there, and the recovery gate is not listed at all.
//
// It reports the state it finds when it is asked, not the state at the instant
// of the refusal. A folder released in between says so, which is the honest
// answer to "why did that fail" once the cause has cleared.
func (r *Runner) AccountSearchRebuildBlockReason(userID, accountID int64, mailboxes []store.Mailbox) string {
	if r == nil {
		return "The sync runner is unavailable."
	}
	if r.context().Err() != nil {
		return "The server is shutting down."
	}
	names := mailboxNamesForReservation(mailboxes)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Checked in the order reserveAccountMailboxesForMaintenance checks it, so
	// the reason named is the one that actually refused the reservation.
	if r.generationRecoveryGatedLocked(userID) {
		// Keyed on the user, not the account: one recovery holds every mail
		// server this tenant has. Saying "this mail server" would read, once it
		// has been repeated per server, as several independent recoveries.
		return "Folder recovery is still pending for this user, and it holds every mail server until it finishes."
	}
	for _, name := range names {
		key, reserved := r.reservedAccountMailboxKeyLocked(userID, accountID, name)
		if !reserved {
			continue
		}
		activity, tracked := r.workActivities[runnerMailboxWorkActivityKey(key)]
		if !tracked {
			return fmt.Sprintf("Another job holds the folder %q. Follow it in Activity, then try again.", name)
		}
		return fmt.Sprintf("%s is already running for the folder %q. Follow it in Activity, then try again.",
			WorkerKindLabel(activity.kind), name)
	}
	return "Whatever held it has since been released — press rebuild again."
}

func (r *Runner) mailboxReservedByAnyAccountLocked(userID int64, mailbox string) bool {
	for key := range r.mailboxRunning {
		if reservationKeyMatchesMailbox(key, userID, mailbox) {
			return true
		}
	}
	return false
}

func (r *Runner) accountMailboxReservedLocked(userID, accountID int64, mailbox string) bool {
	_, reserved := r.reservedAccountMailboxKeyLocked(userID, accountID, mailbox)
	return reserved
}

// reservedAccountMailboxKeyLocked answers accountMailboxReservedLocked's
// question and also says which of the two keys carries the reservation. The
// diagnostics need that key to look the holder's work activity up, and asking
// through one function keeps "is it reserved" and "by which key" from ever
// disagreeing.
func (r *Runner) reservedAccountMailboxKeyLocked(userID, accountID int64, mailbox string) (string, bool) {
	if key := mailboxKey(userID, mailbox); r.mailboxRunning[key] {
		return key, true
	}
	if key := accountMailboxKey(userID, accountID, mailbox); r.mailboxRunning[key] {
		return key, true
	}
	return "", false
}

func reservationKeyMatchesMailbox(key string, userID int64, mailbox string) bool {
	mailbox = strings.ToLower(strings.TrimSpace(mailbox))
	if mailbox == "" {
		return false
	}
	if key == mailboxKey(userID, mailbox) {
		return true
	}
	prefix := fmt.Sprintf("%d:", userID)
	if !strings.HasPrefix(key, prefix) {
		return false
	}
	rest := strings.TrimPrefix(key, prefix)
	parts := strings.SplitN(rest, ":", 2)
	if len(parts) != 2 {
		return false
	}
	if _, err := strconv.ParseInt(parts[0], 10, 64); err != nil {
		return false
	}
	return parts[1] == mailbox
}

func mailboxKey(userID int64, mailbox string) string {
	return fmt.Sprintf("%d:%s", userID, strings.ToLower(strings.TrimSpace(mailbox)))
}

func mailboxKeys(userID int64, mailboxes []string) []string {
	keys := make([]string, 0, len(mailboxes))
	for _, mailbox := range mailboxes {
		keys = append(keys, mailboxKey(userID, mailbox))
	}
	return keys
}

func accountMailboxKey(userID, accountID int64, mailbox string) string {
	return fmt.Sprintf("%d:%d:%s", userID, accountID, strings.ToLower(strings.TrimSpace(mailbox)))
}

func parseAccountMailboxKey(key string) (int64, int64, string, bool) {
	parts := strings.SplitN(key, ":", 3)
	if len(parts) != 3 || strings.TrimSpace(parts[2]) == "" {
		return 0, 0, "", false
	}
	userID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || userID <= 0 {
		return 0, 0, "", false
	}
	accountID, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || accountID <= 0 {
		return 0, 0, "", false
	}
	return userID, accountID, strings.ToLower(strings.TrimSpace(parts[2])), true
}

func accountMailboxKeys(userID, accountID int64, mailboxes []string) []string {
	keys := make([]string, 0, len(mailboxes))
	for _, mailbox := range mailboxes {
		keys = append(keys, accountMailboxKey(userID, accountID, mailbox))
	}
	return keys
}
