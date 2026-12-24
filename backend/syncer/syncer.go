// File overview: Core IMAP sync service. It coordinates mailbox discovery, message fetch, blob storage, parsing, database writes, and search indexing.

package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"rolltop/backend/blob"
	"rolltop/backend/plugins"
	"rolltop/backend/search"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

// MailboxInfo is the mailbox discovery record returned by a Fetcher. Attributes
// preserve IMAP LIST special-use metadata so discovery can distinguish folders
// such as Junk even when the remote name is provider-specific.
type MailboxInfo struct {
	Name       string
	Attributes []string
}

const (
	// MaxTrainingCandidateCount bounds one read-only IMAP training scan. Callers
	// can make additional explicit requests, but a single operation cannot make
	// an unbounded mailbox download.
	MaxTrainingCandidateCount = 5000
	// MaxTrainingCandidateBodyBytes is the protocol-level BODY.PEEK partial size
	// used for personal spam-training candidates.
	MaxTrainingCandidateBodyBytes = 512 * 1024
)

// TrainingCandidateQuery describes a bounded, read-only mailbox sample. IMAP
// evaluates date criteria at day precision; callers that need exact cutoffs
// should also check the returned InternalDate.
type TrainingCandidateQuery struct {
	Since    time.Time
	Before   time.Time
	SeenOnly bool
	Limit    int
}

// TrainingCandidateMetadata is the header-level information used to preview
// and filter a training sample before any raw message content is downloaded.
type TrainingCandidateMetadata struct {
	Mailbox      string
	UID          uint32
	Date         time.Time
	InternalDate time.Time
	Size         int64
	Flags        []string
	Subject      string
	From         []string
	To           []string
	MessageID    string
}

// TrainingCandidateSearch reports the full number of remote matches and the
// newest bounded metadata sample selected by the query limit.
type TrainingCandidateSearch struct {
	Matched    int
	Candidates []TrainingCandidateMetadata
}

// TrainingCandidate is an ephemeral IMAP message sample. Raw is never larger
// than MaxTrainingCandidateBodyBytes and is not persisted by the fetcher.
type TrainingCandidate struct {
	FetchedMessage
	Truncated bool
}

// TrainingCandidateFetcher is an optional read-only capability used by
// personal classifiers. It intentionally remains separate from Fetcher so
// ordinary synchronization implementations and test doubles need not support
// training scans.
type TrainingCandidateFetcher interface {
	SearchTrainingCandidates(ctx context.Context, account store.MailAccount, mailbox string, query TrainingCandidateQuery) (TrainingCandidateSearch, error)
	FetchTrainingCandidates(ctx context.Context, account store.MailAccount, mailbox string, uids []uint32, handle func(TrainingCandidate) error) error
}

// MailboxStatus mirrors IMAP STATUS counters used for planning and UI progress.
type MailboxStatus struct {
	Messages    uint32
	Unseen      uint32
	UIDNext     uint32
	UIDValidity uint32
}

// MailboxPlan combines a mailbox name, remote status, last local UID, and estimated pending work.
type MailboxPlan struct {
	Name    string
	Status  MailboxStatus
	LastUID uint32
	Pending int
	// StatusErr is why the server's counters for this folder could not be read.
	// The folder fails on its own turn, and the ones behind it are still planned.
	StatusErr error
}

// FetchedMessage is a raw message body plus IMAP metadata streamed from Fetcher to Service.
type FetchedMessage struct {
	Mailbox     string
	UID         uint32
	UIDValidity uint32
	// AppendUIDAuthoritative is true only when UID and UIDValidity came from
	// the server's UIDPLUS APPENDUID response for this append operation.
	AppendUIDAuthoritative bool
	Date                   time.Time
	InternalDate           time.Time
	Size                   int64
	Flags                  []string
	Raw                    []byte
}

// Fetcher is the narrow IMAP boundary used by sync. Keeping this interface here
// lets tests substitute fake servers while the real imapclient package handles
// protocol details and password decryption.
type Fetcher interface {
	ListMailboxes(ctx context.Context, account store.MailAccount) ([]MailboxInfo, error)
	MailboxStatus(ctx context.Context, account store.MailAccount, mailbox string) (MailboxStatus, error)
	UIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error)
	FetchMailbox(ctx context.Context, account store.MailAccount, mailbox string, afterUID uint32, handle func(FetchedMessage) error) error
	FetchMessage(ctx context.Context, account store.MailAccount, mailbox string, uid uint32) (FetchedMessage, error)
	AppendMessage(ctx context.Context, account store.MailAccount, mailbox string, raw []byte, messageID string, date time.Time) (FetchedMessage, error)
	SetSeen(ctx context.Context, account store.MailAccount, mailbox string, uid uint32, seen bool) error
	SeenUIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error)
	SetFlagged(ctx context.Context, account store.MailAccount, mailbox string, uid uint32, flagged bool) error
	FlaggedUIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error)
	MoveMessage(ctx context.Context, account store.MailAccount, sourceMailbox string, destMailbox string, uid uint32) error
}

// MailSender is the SMTP boundary used by filter-style background actions.
type MailSender interface {
	Send(ctx context.Context, account store.MailAccount, msg smtpclient.Message) ([]byte, error)
}

// Service is the sync orchestrator. It owns no goroutine scheduling itself; the
// Runner decides when work starts, then Service performs one account/mailbox sync
// against Store, Blob, Search, and Fetcher dependencies.
type Service struct {
	Store  *store.Store
	Blobs  *blob.Store
	Search *search.Service

	// reconcileMu guards lastReconciled, the paced clock for folders too large
	// to reconcile on every turn.
	reconcileMu    sync.Mutex
	lastReconciled map[mailboxReconcileKey]time.Time
	Fetcher        Fetcher
	Sender         MailSender

	// Lifetime is the process-scoped context background runs — moves, copies,
	// Trash purges — derive from, so shutdown interrupts them instead of
	// leaving them racing the closing database. Nil means context.Background,
	// which keeps tests and direct callers working unchanged.
	Lifetime context.Context

	// RegisterRunCancel and UnregisterRunCancel let the Runner track a
	// cancellation for Service-owned background runs, so the sync-run cancel
	// API actually stops the worker instead of only stamping the row.
	RegisterRunCancel   func(userID, runID int64, cancel context.CancelFunc)
	UnregisterRunCancel func(runID int64)

	// AccountSyncOutcome reports each account turn's result so the Runner can
	// track per-account health and back off a failing server.
	AccountSyncOutcome func(userID, accountID int64, err error)

	BlobRetention        time.Duration
	Notify               func(userID int64)
	NotifyProgress       func(userID int64)
	ScheduleInboxArrival func(userID, accountID int64, due time.Time)
	NotifyRestoredState  func(userID int64)
	// MailboxGenerationRecoveryStarted closes the tenant's recovery gate. The
	// context identifies the sync job that discovered the reset so the gate can
	// cancel the tenant's other ordinary work without cancelling the caller,
	// which still owes durable bookkeeping before it defers to recovery.
	MailboxGenerationRecoveryStarted func(ctx context.Context, userID int64)
	// DeferMailboxGenerationRebuilds makes ordinary Runner-scheduled syncs
	// yield newly discovered generation markers to the serialized recovery
	// worker. Direct Service callers retain the synchronous behavior used by
	// maintenance tools and focused tests.
	DeferMailboxGenerationRebuilds bool
	// AllowBackgroundAttachmentHydration preserves the legacy behavior of
	// fetching uncached historical raw messages solely to enrich attachment text.
	// It is disabled in production: explicit full-text rebuilds are the opt-in
	// path for that potentially large remote operation.
	AllowBackgroundAttachmentHydration bool
	PluginDir                          string
	MasterKey                          []byte

	pluginOnce     sync.Once
	pluginLoadErr  error
	backendPlugins *plugins.BackendManager

	// droppedSearchIndex counts, per tenant, the search documents a failing
	// index write had to discard, so the log reports them at a bounded rate
	// instead of per batch and attributes them to the tenant that lost them.
	droppedSearchIndexMu sync.Mutex
	droppedSearchIndex   map[int64]*droppedSearchIndexTally

	// emptyTrashRetryDelay spaces the attempts one Trash batch gets when the
	// connection it deletes over dies. It is overridden only by focused tests,
	// which must not sleep through the production pause.
	emptyTrashRetryDelay time.Duration

	attachmentIndexMu         sync.Mutex
	attachmentIndexCursor     map[int64]int64
	attachmentIndexRetryAfter map[attachmentIndexRetryKey]time.Time
	attachmentIndexLastPrune  time.Time
	attachmentIndexContinueAt map[int64]time.Time
	// attachmentIndexContinuationDelay is overridden only by focused tests.
	attachmentIndexContinuationDelay time.Duration

	// searchBacklog tracks the sweep that finds search-visible mail carrying no
	// document at all. See search_backlog.go.
	searchBacklogMu       sync.Mutex
	searchBacklogCursor   map[int64]int64
	searchBacklogSettled  map[int64]time.Time
	searchBacklogInterval time.Duration

	// mailboxBackoff holds the folders whose last attempt failed. See
	// mailbox_backoff.go.
	mailboxBackoffMu sync.Mutex
	mailboxBackoff   map[mailboxBackoffKey]mailboxBackoffState
	lostConnections  map[mailboxAccountKey]lostConnections
}

const (
	inlineMetadataSyncLimit = 10000
	// largeMailboxReconcileInterval bounds how often a folder above that limit
	// pays for a full UID listing. It is a pace, not a gate: the folder is always
	// reconciled eventually, which is what stops mail deleted elsewhere from
	// living on in the mirror.
	largeMailboxReconcileInterval         = 30 * time.Minute
	mailboxGenerationBlobCleanupBatchSize = 25
)

// backgroundContext is the parent for Service-owned background runs.
func (s *Service) backgroundContext() context.Context {
	if s != nil && s.Lifetime != nil {
		return s.Lifetime
	}
	return context.Background()
}

// beginRunCancellation wraps one background run's context so the sync-run
// cancel API can stop the worker, not only stamp the row. The returned finish
// must be called when the run ends.
func (s *Service) beginRunCancellation(ctx context.Context, userID, runID int64) (context.Context, func()) {
	ctx, cancel := context.WithCancel(ctx)
	if s.RegisterRunCancel == nil || s.UnregisterRunCancel == nil {
		return ctx, cancel
	}
	s.RegisterRunCancel(userID, runID, cancel)
	return ctx, func() {
		s.UnregisterRunCancel(runID)
		cancel()
	}
}

func (s *Service) initBackendPlugins() error {
	if s == nil {
		return nil
	}
	s.pluginOnce.Do(func() {
		root := strings.TrimSpace(s.PluginDir)
		if root == "" {
			root = "plugins"
		}
		manifests, err := plugins.LoadManifests(filepath.Clean(root))
		if err != nil {
			s.pluginLoadErr = err
			return
		}
		s.backendPlugins = plugins.NewBackendManager(root, manifests)
	})
	return s.pluginLoadErr
}

func (s *Service) backendPlugin(pluginID string) (plugins.BackendPlugin, bool, error) {
	if s == nil {
		return nil, false, nil
	}
	if err := s.initBackendPlugins(); err != nil {
		return nil, false, err
	}
	if s.backendPlugins == nil {
		return nil, false, nil
	}
	return s.backendPlugins.Plugin(pluginID)
}

func (s *Service) enabledBackendPlugins(ctx context.Context) ([]plugins.BackendPlugin, error) {
	if s == nil {
		return nil, nil
	}
	generationRecoveryPhase(ctx, "plugin-discovery", "load-manifests")
	if err := s.initBackendPlugins(); err != nil {
		return nil, err
	}
	if s.backendPlugins == nil {
		return nil, nil
	}
	ids := s.backendPlugins.PluginIDs()
	out := make([]plugins.BackendPlugin, 0, len(ids))
	for _, pluginID := range ids {
		generationRecoveryPhase(ctx, "plugin-discovery", pluginID)
		if !s.pluginEnabled(ctx, pluginID) {
			continue
		}
		plugin, ok, err := s.backendPlugin(pluginID)
		if err != nil {
			log.Printf("backend plugin %s skipped during sync after load failure: %v", pluginID, err)
			continue
		}
		if ok && plugin != nil {
			out = append(out, plugin)
		}
	}
	return out, nil
}

// SyncUser syncs every configured account for a user using each account's auto
// mailbox plan. Runner normally decomposes this into mailbox jobs, but tests and
// direct callers can still use this whole-account entrypoint.
func (s *Service) SyncUser(ctx context.Context, userID int64) (store.SyncRun, error) {
	return s.syncUser(ctx, userID, nil)
}

// SyncUserMailboxes applies the same requested folder names to every account on
// the user. It is used for global priority jobs like refreshing INBOX after a
// webhook.
func (s *Service) SyncUserMailboxes(ctx context.Context, userID int64, mailboxNames []string) (store.SyncRun, error) {
	return s.syncUser(ctx, userID, mailboxNames)
}

// SyncUserAccountMailboxes targets one IMAP server, which avoids ambiguous folder
// names when multiple accounts contain the same mailbox path.
func (s *Service) SyncUserAccountMailboxes(ctx context.Context, userID, accountID int64, mailboxNames []string) (store.SyncRun, error) {
	return s.syncUserAccountMailboxes(ctx, userID, accountID, mailboxNames, syncAccountOptions{})
}

func (s *Service) syncUserAccountMailboxes(ctx context.Context, userID, accountID int64,
	mailboxNames []string, options syncAccountOptions,
) (store.SyncRun, error) {
	if s.Fetcher == nil {
		return store.SyncRun{}, errors.New("sync fetcher is not configured")
	}
	account, err := s.Store.GetMailAccountForUser(ctx, userID, accountID)
	if err != nil {
		return store.SyncRun{}, err
	}
	return s.syncAccount(ctx, userID, account, mailboxNames, options)
}

// RecoverUserAccountMailboxGeneration runs one scheduler-bounded generation
// recovery turn. Pending flag uploads are tenant-wide work and are deliberately
// deferred until recovery releases its gate; otherwise a single mailbox turn can
// perform hundreds of unrelated IMAP commands before fetching its first body.
func (s *Service) RecoverUserAccountMailboxGeneration(ctx context.Context, userID, accountID int64, mailboxName string) (store.SyncRun, error) {
	if s.Fetcher == nil {
		return store.SyncRun{}, errors.New("sync fetcher is not configured")
	}
	account, err := s.Store.GetMailAccountForUser(ctx, userID, accountID)
	if err != nil {
		return store.SyncRun{}, err
	}
	return s.syncAccount(ctx, userID, account, []string{mailboxName}, syncAccountOptions{generationRecovery: true})
}

// DiscoverMailboxes refreshes local mailbox rows and remote STATUS counters
// without fetching message bodies. The UI uses this for folder lists and stale
// sync clues even when a full sync is not running.
func (s *Service) DiscoverMailboxes(ctx context.Context, userID int64) (int, error) {
	if s.Fetcher == nil {
		return 0, errors.New("sync fetcher is not configured")
	}
	var endSessions func()
	ctx, endSessions = WithAccountSessionScope(ctx)
	defer endSessions()
	accounts, err := s.Store.ListMailAccountsForUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	defer s.notify(userID)
	count := 0
	for _, account := range accounts {
		configured := strings.TrimSpace(account.Mailbox)
		if configured == "" {
			configured = store.DefaultMailboxPattern
		}
		infos, err := s.configuredMailboxes(ctx, account, configured)
		if err != nil {
			return count, err
		}
		for _, info := range infos {
			mb, err := s.Store.GetOrCreateMailboxFromDiscovery(ctx, userID, account.ID, info.Name,
				mailboxSpecialUseRole(info.Attributes), info.Attributes)
			if err != nil {
				return count, err
			}
			if wait, reason := s.mailboxSyncWait(userID, account.ID, mb.Name); wait > 0 {
				log.Printf("skip mailbox status user_id=%d account_id=%d mailbox=%q reason=folder-backoff wait=%s: %s",
					userID, account.ID, mb.Name, wait.Round(time.Second), reason)
			} else if status, err := s.Fetcher.MailboxStatus(ctx, account, mb.Name); err == nil {
				s.recordMailboxStatus(ctx, userID, mb, status)
			} else {
				log.Printf("refresh mailbox status user_id=%d account_id=%d mailbox=%s: %v", userID, account.ID, mb.Name, err)
			}
			count++
		}
	}
	return count, nil
}

// AutoMailboxNames returns the effective set of folders that an account-wide sync
// should visit. It respects per-folder sync modes and prioritizes inbox-like
// names so fresh mail is mirrored before archival folders.
func (s *Service) AutoMailboxNames(ctx context.Context, userID int64) ([]string, error) {
	accounts, err := s.Store.ListMailAccountsForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, account := range accounts {
		names, err := s.mailboxesToSync(ctx, account, nil)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			key := strings.ToLower(strings.TrimSpace(name))
			if key != "" && !seen[key] {
				seen[key] = true
				out = append(out, name)
			}
		}
	}
	return prioritizeInbox(out), nil
}

// syncUser is the common multi-account loop. It returns the first run record so
// callers have something stable to display even when the user owns several IMAP
// accounts.
func (s *Service) syncUser(ctx context.Context, userID int64, requestedMailboxes []string) (store.SyncRun, error) {
	return s.syncUserWithOptions(ctx, userID, requestedMailboxes, syncAccountOptions{})
}

func (s *Service) syncUserWithOptions(ctx context.Context, userID int64, requestedMailboxes []string,
	options syncAccountOptions,
) (store.SyncRun, error) {
	if s.Fetcher == nil {
		return store.SyncRun{}, errors.New("sync fetcher is not configured")
	}
	if !options.deferOrdinaryMaintenanceNow() {
		completedCleanups, failedCleanups, cleanupErr := s.drainPendingBlobCleanupsForUser(ctx, userID, genericBlobCleanupOpportunisticLimit)
		if cleanupErr != nil {
			log.Printf("generic blob cleanup user_id=%d: %v", userID, cleanupErr)
		} else if failedCleanups > 0 {
			log.Printf("generic blob cleanup user_id=%d completed=%d failed=%d", userID, completedCleanups, failedCleanups)
		}
	}
	accounts, err := s.Store.ListMailAccountsForUser(ctx, userID)
	if err != nil {
		return store.SyncRun{}, err
	}
	if len(accounts) == 0 {
		return store.SyncRun{}, store.ErrNotFound
	}
	var first store.SyncRun
	var accountErrs []error
	for _, account := range accounts {
		run, err := s.syncAccount(ctx, userID, account, requestedMailboxes, options)
		if first.ID == 0 {
			first = run
		}
		if err == nil {
			continue
		}
		// A paused turn or a dead context gets nothing out of visiting the
		// remaining accounts now; everything else is one account's problem.
		// Returning on the first failure let a single unreachable server block
		// the same mailbox job on every other account the user has.
		if errors.Is(err, ErrSyncTurnPaused) || ctx.Err() != nil {
			if len(accountErrs) > 0 {
				log.Printf("sync user_id=%d: earlier account failures before pause/cancel: %v",
					userID, errors.Join(accountErrs...))
			}
			return first, err
		}
		accountErrs = append(accountErrs, fmt.Errorf("account %d (%s): %w", account.ID, account.Host, err))
	}
	return first, errors.Join(accountErrs...)
}

// syncAccount is the main incremental sync pipeline:
// 1. create a sync_runs row for UI progress,
// 2. plan folders from IMAP STATUS and last stored UID,
// 3. normally push pending local Seen/Flagged changes (recovery defers them),
// 4. fetch only UIDs newer than each mailbox's last UID,
// 5. store blobs/message rows/attachments/search documents, and
// 6. reconcile lightweight metadata for small folders.
// The defer marks interrupted runs when the process context is cancelled.
type syncAccountOptions struct {
	generationRecovery bool
	deferPendingFlags  bool
	deferMaintenance   func() bool
	runDiagnostics     *syncRunDiagnostics
	onRunStarted       func(int64)
	onRunFinished      func(int64)
}

func (o syncAccountOptions) deferOrdinaryMaintenanceNow() bool {
	return !o.generationRecovery && o.deferMaintenance != nil && o.deferMaintenance()
}

func (s *Service) syncAccount(ctx context.Context, userID int64, account store.MailAccount, requestedMailboxes []string, options syncAccountOptions) (store.SyncRun, error) {
	run, err := s.syncAccountTurn(ctx, userID, account, requestedMailboxes, options)
	if errors.Is(err, errMailboxesWaiting) {
		return run, nil
	}
	// Report the turn's outcome for per-account health tracking. A paused turn
	// is a healthy one; the hook treats it as success.
	if s.AccountSyncOutcome != nil {
		s.AccountSyncOutcome(userID, account.ID, err)
	}
	return run, err
}

func (s *Service) syncAccountTurn(ctx context.Context, userID int64, account store.MailAccount, requestedMailboxes []string, options syncAccountOptions) (store.SyncRun, error) {
	ctx = withSyncRunDiagnostics(ctx, options.runDiagnostics)
	// One turn shares one connection per account: planning, fetching, flag
	// syncs and reconciliation all reuse it instead of paying a login each.
	var endSessions func()
	ctx, endSessions = WithAccountSessionScope(ctx)
	defer endSessions()
	generationRecoveryPhase(ctx, "sqlite-create-sync-run", "")
	run, err := s.Store.CreateSyncRun(ctx, userID, account.ID)
	if err != nil {
		return store.SyncRun{}, err
	}
	if options.onRunStarted != nil {
		options.onRunStarted(run.ID)
	}

	progress := store.SyncProgress{}
	// Progress is counted per message and published on a pace. A folder being
	// repaired or resynced walks thousands of messages and skips most of them,
	// and every one of those steps used to cost a row write and a broadcast
	// before the message itself cost anything. Folder boundaries still commit,
	// so what a turn mirrored is durable alongside the checkpoint that proves it.
	reportProgress := s.syncProgressReporter(userID, run.ID, &progress)
	if len(requestedMailboxes) == 1 {
		progress.CurrentMailbox = strings.TrimSpace(requestedMailboxes[0])
		if progress.CurrentMailbox != "" {
			progress.MailboxesTotal = 1
		}
	}
	status := "ok"
	errText := ""
	// A bounded turn that pauses on its own budget is a normal incremental pass,
	// not an interruption: its checkpoint is durable and the next turn resumes.
	paused := false
	turn := &mailboxTurn{service: s, userID: userID, accountID: account.ID, recovery: options.generationRecovery}
	defer func() {
		if options.onRunFinished != nil {
			defer options.onRunFinished(run.ID)
		}
		if !paused && ctx.Err() != nil && (status != "ok" || progress.MailboxesDone < progress.MailboxesTotal) {
			status = "interrupted"
			errText = "Server stopped before this sync finished."
		}
		status, errText = turn.note(status, errText)
		if err := s.Store.FinishSyncRun(context.Background(), userID, run.ID, status, progress, errText); err != nil {
			log.Printf("finish sync run user_id=%d run_id=%d: %v", userID, run.ID, err)
		}
		s.notify(userID)
	}()
	if progress.CurrentMailbox != "" {
		if err := s.updateSyncProgress(ctx, userID, run.ID, progress); err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
	}

	generationRecoveryPhase(ctx, "mailbox-selection", "")
	mailboxNames, err := s.mailboxesToSync(ctx, account, requestedMailboxes)
	if err != nil {
		status = "failed"
		errText = err.Error()
		return run, err
	}
	if !options.generationRecovery {
		var waiting []string
		mailboxNames, waiting = s.dropWaitingMailboxes(userID, account.ID, mailboxNames)
		if len(waiting) > 0 {
			// Said on the run, like the missing folders below: a run that left a
			// folder out must not read as one that found nothing new in it.
			errText = fmt.Sprintf("These folders are waiting for their next attempt: %s.", strings.Join(waiting, "; "))
			if len(mailboxNames) == 0 {
				return run, errMailboxesWaiting
			}
		}
	}
	generationRecoveryPhase(ctx, "sqlite-last-uids", "")
	lastUIDs, err := s.Store.LastUIDs(ctx, userID, account.ID)
	if err != nil {
		status = "failed"
		errText = err.Error()
		return run, err
	}
	generationRecoveryPhase(ctx, "imap-mailbox-status", "")
	// Planning issues one remote STATUS per folder with no other progress
	// writes, so a slow server could leave the run row silent long enough for
	// the stale-run reconciler to stamp it interrupted. The heartbeat keeps
	// updated_at moving at the reporter's own pace.
	plan, missingMailboxes, planErr := s.planMailboxes(ctx, account, mailboxNames, lastUIDs, func(name string) {
		progress.CurrentMailbox = name
		if err := reportProgress.step(ctx); err != nil {
			log.Printf("sync planning heartbeat user_id=%d account_id=%d mailbox=%q: %v", userID, account.ID, name, err)
		}
	})
	if len(missingMailboxes) > 0 {
		// Said on the run rather than returned. The account is not failing --
		// everything it does have is still being synced -- and a returned error
		// would report it broken and put it in backoff, which is what a folder
		// deleted on the server used to cost every other folder on the account.
		// What is left is a folder the mirror still holds mail for that the
		// server no longer has, which only the user can settle, so it is stated
		// where they can see it, once per run and per account. A later failure
		// in the same run overwrites this, because that is the more urgent of
		// the two answers.
		errText = joinRunNotes(errText,
			fmt.Sprintf("These folders are no longer on the server: %s.", strings.Join(missingMailboxes, ", ")))
	}
	requestedSet := requestedMailboxSet(requestedMailboxes)
	progress.MailboxesTotal = len(plan)
	for _, item := range plan {
		progress.MessagesTotal += item.Pending
	}
	s.updateSyncProgress(ctx, userID, run.ID, progress)

	deferOrdinaryMaintenance := options.deferOrdinaryMaintenanceNow()
	if options.generationRecovery {
		log.Printf("recover mailbox generation phase user_id=%d account_id=%d phase=defer-pending-flags", userID, account.ID)
	} else if options.deferPendingFlags || deferOrdinaryMaintenance {
		log.Printf("sync user_id=%d account_id=%d phase=defer-pending-flags reason=mailbox-generation-recovery", userID, account.ID)
	} else {
		// A stuck flag write is one message's problem, not the account's:
		// failing the turn here blocked body fetching for as long as the STORE
		// kept failing, and the flag stays queued either way — the next turn
		// retries it. Only a dead context still ends the turn.
		if err := s.PushPendingReadState(ctx, userID, 500); err != nil {
			if ctx.Err() != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			log.Printf("push pending read state user_id=%d account_id=%d: %v", userID, account.ID, err)
		}
		if err := s.PushPendingStarState(ctx, userID, 500); err != nil {
			if ctx.Err() != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			log.Printf("push pending star state user_id=%d account_id=%d: %v", userID, account.ID, err)
		}
	}
	if planErr != nil {
		status = "failed"
		errText = planErr.Error()
		return run, planErr
	}

	for _, planned := range plan {
		mailboxName := planned.Name
		if syncTurnBudgetSpent(ctx) && syncTurnMadeProgress(progress) {
			// Do not open another folder with no time left to fetch from it. The
			// rest of the plan is replanned from durable state next turn.
			paused = true
			log.Printf("sync user_id=%d account_id=%d mailbox=%q paused: turn budget spent, mailboxes_done=%d/%d stored=%d skipped=%d",
				userID, account.ID, mailboxName, progress.MailboxesDone, progress.MailboxesTotal,
				progress.MessagesStored, progress.MessagesSkipped)
			return run, ErrSyncTurnPaused
		}
		if planned.StatusErr != nil {
			if turn.isolate(ctx, mailboxName, planned.StatusErr, false) {
				continue
			}
			status = "failed"
			errText = planned.StatusErr.Error()
			return run, planned.StatusErr
		}
		storedBefore := progress.MessagesStored
		mailboxLastUIDAtStart := planned.LastUID
		generationRecoveryCheckpoint(ctx, mailboxLastUIDAtStart)
		progress.CurrentMailbox = mailboxName
		progress.CurrentUID = mailboxLastUIDAtStart
		s.updateSyncProgress(ctx, userID, run.ID, progress)

		generationRecoveryPhase(ctx, "sqlite-get-mailbox", "")
		mailbox, err := s.Store.GetOrCreateMailbox(ctx, userID, account.ID, mailboxName)
		if err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
		generationRecoveryPhase(ctx, "sqlite-generation-state", "")
		generationReset, err := s.ResetMailboxGenerationIfNeeded(ctx, userID, account, mailbox,
			planned.Status.UIDValidity, planned.Status.UIDNext)
		if err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
		if generationReset {
			previousPending := planned.Pending
			planned.LastUID = 0
			planned.Pending = 0
			if planned.Status.UIDNext > 0 {
				planned.Pending = int(planned.Status.UIDNext - 1)
			}
			progress.MessagesTotal += planned.Pending - previousPending
			if progress.MessagesTotal < progress.MessagesSeen {
				progress.MessagesTotal = progress.MessagesSeen
			}
			mailboxLastUIDAtStart = 0
			lastUIDs[mailboxName] = 0
			mailbox.LastUID = 0
			log.Printf("reset mailbox generation user_id=%d account_id=%d mailbox=%s uidvalidity=%d", userID, account.ID, mailboxName, planned.Status.UIDValidity)
		}
		generationRebuildPending := false
		generationArrivalUIDFloor := uint32(0)
		if planned.Status.UIDValidity > 0 {
			generationRebuildPending, err = s.Store.MailboxGenerationRebuildPending(ctx, userID, account.ID, mailbox.ID, planned.Status.UIDValidity)
			if err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			if generationRebuildPending {
				if planned.Status.UIDNext > 0 {
					generationArrivalUIDFloor, err = s.Store.InitializeMailboxGenerationRebuildArrivalUIDFloor(ctx,
						userID, account.ID, mailbox.ID, planned.Status.UIDValidity, planned.Status.UIDNext)
				} else {
					generationArrivalUIDFloor, err = s.Store.MailboxGenerationRebuildArrivalUIDFloor(ctx,
						userID, account.ID, mailbox.ID, planned.Status.UIDValidity)
				}
				if err != nil {
					status = "failed"
					errText = err.Error()
					return run, err
				}
			}
		}
		if generationRebuildPending && s.DeferMailboxGenerationRebuilds && !options.generationRecovery {
			// An ordinary Inbox bypass may discover a second UIDVALIDITY change
			// while another mailbox is recovering. Persist the STATUS snapshot,
			// then leave all message fetches to the per-tenant recovery worker so
			// this sync cannot start another untracked rebuild inline.
			if err := s.Store.UpdateMailboxRemoteStatusForGeneration(ctx, userID, account.ID, mailbox.ID,
				int(planned.Status.Messages), int(planned.Status.Unseen), planned.Status.UIDNext,
				planned.Status.UIDValidity); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			progress.CurrentMailbox = mailboxName
			progress.CurrentUID = mailboxLastUIDAtStart
			if err := s.updateSyncProgress(ctx, userID, run.ID, progress); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			log.Printf("queue mailbox generation recovery user_id=%d account_id=%d mailbox=%q reason=serialized-recovery",
				userID, account.ID, mailboxName)
			// ResetMailboxGenerationIfNeeded already signals for a fresh marker.
			// A marker restored from disk still needs to wake the worker.
			if !generationReset && s.MailboxGenerationRecoveryStarted != nil {
				s.MailboxGenerationRecoveryStarted(ctx, userID)
			}
			return run, nil
		}
		rebuildInProgress := generationReset || generationRebuildPending
		isPostRebuildArrival := func(item FetchedMessage) bool {
			return rebuildInProgress && generationArrivalUIDFloor > 0 && item.UID >= generationArrivalUIDFloor
		}
		shouldNotifyFetchedItem := func(item FetchedMessage) bool {
			if isPostRebuildArrival(item) {
				return mailboxReceivesNewMailNotifications(mailbox)
			}
			return !rebuildInProgress && shouldNotifyNewMail(mailbox, mailboxLastUIDAtStart, item)
		}
		shouldCancelSnoozeForFetchedItem := func(item FetchedMessage, notifyNewMail bool) bool {
			if notifyNewMail {
				return false
			}
			if isPostRebuildArrival(item) {
				return true
			}
			return !rebuildInProgress && shouldCancelSnoozeForNewMessage(mailbox, mailboxLastUIDAtStart, item)
		}
		if planned.Status.UIDValidity == 0 {
			status = "failed"
			errText = "mailbox sync requires a known UIDVALIDITY"
			return run, errors.New(errText)
		}
		if err := s.Store.UpdateMailboxRemoteStatusForGeneration(ctx, userID, account.ID, mailbox.ID,
			int(planned.Status.Messages), int(planned.Status.Unseen), planned.Status.UIDNext, planned.Status.UIDValidity); err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
		if planned.Status.UIDValidity > 0 {
			mailbox.UIDValidity = int64(planned.Status.UIDValidity)
		}
		if generationRebuildPending && generationArrivalUIDFloor > 0 {
			if err := s.replayStoredGenerationRebuildArrivals(ctx, userID, account, mailbox,
				planned.Status.UIDValidity, generationArrivalUIDFloor, run.ID, &progress); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
		}
		repairRequested := requestedSet[strings.ToLower(mailboxName)] && !rebuildInProgress
		if repairRequested && options.deferOrdinaryMaintenanceNow() {
			log.Printf("defer incomplete mailbox repair user_id=%d account_id=%d mailbox=%q reason=mailbox-generation-recovery",
				userID, account.ID, mailboxName)
			repairRequested = false
		}
		repairedPlan, repaired, err := s.repairRequestedIncompleteMailbox(ctx, userID, account, mailbox, planned,
			repairRequested, run.ID, &progress)
		if err != nil {
			if syncTurnPausedWithProgress(ctx, progress, err) {
				// The repair mirrored part of the folder before its time ran out.
				// Report a pause so the next turn continues with a smaller missing
				// set instead of recording a failed sync.
				paused = true
				s.recordMailboxSyncSuccess(userID, account.ID, mailboxName)
				progress.CurrentUID = repairedPlan.LastUID
				progressCtx, cancelProgress := finishPausedTurnContext(ctx)
				s.updateSyncProgress(progressCtx, userID, run.ID, progress)
				cancelProgress()
				log.Printf("sync user_id=%d account_id=%d mailbox=%q paused on its turn budget during folder repair: seen=%d stored=%d last_uid=%d",
					userID, account.ID, mailboxName, progress.MessagesSeen, progress.MessagesStored, repairedPlan.LastUID)
				return run, ErrSyncTurnPaused
			}
			if turn.isolate(ctx, mailboxName, err, progress.MessagesStored > storedBefore) {
				s.reconcileMailboxInTurn(ctx, userID, account, mailbox, planned, options)
				reportProgress.commit(ctx)
				continue
			}
			status = "failed"
			errText = err.Error()
			return run, err
		}
		if repaired {
			planned = repairedPlan
			mailboxLastUIDAtStart = planned.LastUID
			lastUIDs[mailboxName] = planned.LastUID
			progress.CurrentUID = planned.LastUID
			if err := s.updateSyncProgress(ctx, userID, run.ID, progress); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
		}
		// Consume an explicit purge before fetching the incremental delta. Newly
		// fetched documents then retain their post-commit markers while the repair
		// pass below restores only missing historical documents.
		if s.Search != nil && mailbox.IncludeInSearch && !generationRebuildPending && !options.deferOrdinaryMaintenanceNow() {
			if _, err := s.Store.PreparePurgedMailboxSearchIndexRepair(ctx, userID, mailbox.ID); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
		}
		generationRecoveryPhase(ctx, "plugin-hook-discovery", "")
		classifiers, storedHooks, err := s.postStorePluginHooks(ctx)
		if err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
		searchBatch := newFetchedSearchIndexBatch(s)
		classificationBatch := newMessageClassificationBatch(s, classifiers)
		completionBatch := newMessageImportCompletionBatch(s, userID)
		if rebuildInProgress {
			if _, ok := s.Fetcher.(UIDValidityMailboxFetcher); !ok {
				status = "failed"
				errText = "mailbox generation rebuild requires a generation-bound fetcher"
				return run, errors.New(errText)
			}
		}
		prepareFetchedItem := func(item FetchedMessage) FetchedMessage {
			if item.Mailbox == "" {
				item.Mailbox = mailboxName
			}
			if item.InternalDate.IsZero() {
				item.InternalDate = time.Now().UTC()
			}
			if item.Size == 0 {
				item.Size = int64(len(item.Raw))
			}
			return item
		}
		storeFetchedItem := func(item FetchedMessage, runStoredHooks bool) (store.MessageRecord, bool, error) {
			indexFetched := !rebuildInProgress || generationReset || options.generationRecovery
			msg, parsed, pendingIndex, err := s.storeFetchedMessage(ctx, userID, account, mailbox, item, indexFetched)
			if err != nil {
				return store.MessageRecord{}, false, err
			}
			completionBatch.Add(msg.ID)
			// A UIDVALIDITY recovery starts from a clean mailbox document scope, so
			// each recovered message can be indexed as it is stored. This avoids a
			// later whole-mailbox audit while never exposing stale documents from
			// the previous generation.
			if indexFetched {
				if err := searchBatch.Add(ctx, pendingIndex); err != nil {
					return store.MessageRecord{}, false, err
				}
				classificationBatch.Add(msg, parsed)
				if searchBatch.Empty() {
					classificationBatch.Flush(ctx)
					if err := ctx.Err(); err != nil {
						return store.MessageRecord{}, false, err
					}
					if len(storedHooks) == 0 {
						if err := completionBatch.Flush(ctx); err != nil {
							return store.MessageRecord{}, false, err
						}
					}
				}
			} else {
				generationRecoveryPhase(ctx, "search-deferred", "generation-rebuild")
			}
			if runStoredHooks && len(storedHooks) > 0 {
				if !rebuildInProgress {
					if err := searchBatch.Flush(ctx); err != nil {
						return store.MessageRecord{}, false, err
					}
					classificationBatch.Flush(ctx)
					if err := ctx.Err(); err != nil {
						return store.MessageRecord{}, false, err
					}
				}
				if err := s.importStoredMessageHooks(ctx, storedHooks, msg, mailbox); err != nil {
					return store.MessageRecord{}, false, err
				}
			}
			if rebuildInProgress || (runStoredHooks && len(storedHooks) > 0) {
				if err := completionBatch.Flush(ctx); err != nil {
					return store.MessageRecord{}, false, err
				}
			}
			return msg, completionBatch.Empty(), nil
		}
		prewarmedUIDs := map[uint32]bool{}
		prewarmHandle := func(item FetchedMessage) error {
			item = prepareFetchedItem(item)
			generationRecoveryPhase(ctx, "sqlite-message-exists", "")
			exists, err := s.Store.MessageExistsByUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
				item.UID, item.UIDValidity)
			if err != nil {
				return err
			}
			if exists {
				return nil
			}
			msg, _, err := storeFetchedItem(item, isPostRebuildArrival(item))
			if err != nil {
				return err
			}
			prewarmedUIDs[item.UID] = true
			progress.MessagesSeen++
			progress.MessagesStored++
			if progress.MessagesTotal < progress.MessagesSeen {
				progress.MessagesTotal = progress.MessagesSeen
			}
			notifyNewMail := shouldNotifyFetchedItem(item)
			if shouldCancelSnoozeForFetchedItem(item, notifyNewMail) {
				if _, err := s.Store.CancelSnoozeForNewMessage(ctx, userID, msg); err != nil {
					return err
				}
			}
			if notifyNewMail {
				if err := s.recordInboxArrival(ctx, userID, run.ID, msg, item, &progress); err != nil {
					return err
				}
			}
			return reportProgress.step(ctx)
		}
		generationRecoverySnapshot := MailboxUIDSnapshot{}
		if generationRebuildPending {
			log.Printf("recover mailbox generation phase user_id=%d account_id=%d mailbox=%q phase=snapshot-and-newest-page after_uid=%d",
				userID, account.ID, mailbox.Name, mailboxLastUIDAtStart)
			var prewarmFatalErr, prewarmErr error
			seedRecoveryProgress := func(snapshot MailboxUIDSnapshot) error {
				completedBefore := mailboxGenerationSnapshotCompletedBefore(snapshot, mailboxLastUIDAtStart)
				// The planner estimates only the remaining UID range. Replace that
				// mailbox contribution with the immutable snapshot total, then seed
				// seen from the durable checkpoint so each bounded turn reports
				// cumulative recovery progress instead of restarting at zero.
				progress.MessagesTotal += len(snapshot.UIDs) - planned.Pending
				progress.MessagesSeen += completedBefore
				if progress.MessagesTotal < progress.MessagesSeen {
					progress.MessagesTotal = progress.MessagesSeen
				}
				return reportProgress.commit(ctx)
			}
			generationRecoverySnapshot, prewarmFatalErr, prewarmErr = s.prewarmPendingMailboxGeneration(ctx,
				userID, account, mailbox, planned.Status.UIDValidity, prewarmHandle, seedRecoveryProgress)
			log.Printf("recover mailbox generation phase complete user_id=%d account_id=%d mailbox=%q phase=snapshot-and-newest-page snapshot_uids=%d prewarmed=%d",
				userID, account.ID, mailbox.Name, len(generationRecoverySnapshot.UIDs), len(prewarmedUIDs))
			if prewarmFatalErr != nil {
				status = "failed"
				errText = prewarmFatalErr.Error()
				return run, prewarmFatalErr
			}
			if prewarmErr != nil && (ctx.Err() != nil || errors.Is(prewarmErr, context.Canceled)) {
				status = "failed"
				errText = prewarmErr.Error()
				return run, prewarmErr
			}
			if prewarmErr != nil && generationRecoverySnapshot.UIDNext == 0 {
				// Production recovery needs the immutable UID snapshot to stop after a
				// bounded turn. Retrying is preferable to falling back to an unbounded
				// mailbox fetch that can starve every other account for this tenant.
				if _, snapshotCapable := s.Fetcher.(MailboxUIDSnapshotFetcher); snapshotCapable {
					status = "failed"
					errText = prewarmErr.Error()
					return run, prewarmErr
				}
			}
			if prewarmErr != nil {
				// A newest-page preview must never become a new prerequisite for
				// completing a recovery after its immutable snapshot was captured.
				log.Printf("prewarm mailbox generation user_id=%d account_id=%d mailbox=%s: %v",
					userID, account.ID, mailbox.Name, prewarmErr)
			}
			if err := searchBatch.Flush(ctx); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			classificationBatch.Flush(ctx)
			if len(prewarmedUIDs) > 0 {
				// Invalidate the saved first page once after the bounded preview is
				// durable. Per-message progress updates use the lightweight event path.
				s.notify(userID)
			}
		}
		var pendingImportUID uint32
		handleFetchedItem := func(item FetchedMessage) error {
			item = prepareFetchedItem(item)
			prewarmed := prewarmedUIDs[item.UID]
			if !prewarmed {
				progress.MessagesSeen++
			}
			progress.CurrentMailbox = item.Mailbox
			progress.CurrentUID = item.UID

			if item.UID <= lastUIDs[mailboxName] {
				if !prewarmed {
					progress.MessagesSkipped++
				}
				if err := reportProgress.step(ctx); err != nil {
					return err
				}
				return pauseSyncTurnIfBudgetSpent(ctx, progress)
			}
			generationRecoveryPhase(ctx, "sqlite-message-exists", "")
			exists, err := s.Store.MessageExistsByUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
				item.UID, item.UIDValidity)
			if err != nil {
				return err
			}
			if exists {
				notifyNewMail := shouldNotifyFetchedItem(item)
				cancelSnooze := shouldCancelSnoozeForFetchedItem(item, notifyNewMail)
				if notifyNewMail || cancelSnooze {
					msg, err := s.Store.GetMessageByUID(ctx, userID, account.ID, mailbox.ID, item.UID)
					if err != nil {
						return err
					}
					storedUIDValidity, err := s.Store.GetMessageUIDValidityForUser(ctx, userID, msg.ID)
					if err != nil {
						return err
					}
					if storedUIDValidity != int64(item.UIDValidity) {
						return store.ErrMailboxGenerationChanged
					}
					if cancelSnooze {
						if _, err := s.Store.CancelSnoozeForNewMessage(ctx, userID, msg); err != nil {
							return err
						}
					}
					if notifyNewMail {
						if err := s.recordInboxArrival(ctx, userID, run.ID, msg, item, &progress); err != nil {
							return err
						}
					}
				}
				if !prewarmed {
					progress.MessagesSkipped++
				}
				if pendingImportUID == 0 && item.UID > lastUIDs[mailboxName] {
					generationRecoveryPhase(ctx, "sqlite-checkpoint", "")
					if err := s.Store.UpdateMailboxLastUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
						item.UID, item.UIDValidity); err != nil {
						return err
					}
					lastUIDs[mailboxName] = item.UID
					generationRecoveryCheckpoint(ctx, item.UID)
				}
				if err := reportProgress.step(ctx); err != nil {
					return err
				}
				return pauseSyncTurnIfBudgetSpent(ctx, progress)
			}
			if prewarmed {
				// A concurrent local purge removed a preview row. Count and store the
				// normal ascending fetch as fresh work instead of losing progress.
				delete(prewarmedUIDs, item.UID)
				progress.MessagesSeen++
			}
			msg, importComplete, err := storeFetchedItem(item, !rebuildInProgress || isPostRebuildArrival(item))
			if err != nil {
				return err
			}
			progress.MessagesStored++
			notifyNewMail := shouldNotifyFetchedItem(item)
			if shouldCancelSnoozeForFetchedItem(item, notifyNewMail) {
				if _, err := s.Store.CancelSnoozeForNewMessage(ctx, userID, msg); err != nil {
					return err
				}
			}
			if notifyNewMail {
				if err := s.recordInboxArrival(ctx, userID, run.ID, msg, item, &progress); err != nil {
					return err
				}
			}
			if !importComplete {
				pendingImportUID = item.UID
			} else if item.UID > lastUIDs[mailboxName] {
				generationRecoveryPhase(ctx, "sqlite-checkpoint", "")
				if err := s.Store.UpdateMailboxLastUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
					item.UID, item.UIDValidity); err != nil {
					return err
				}
				lastUIDs[mailboxName] = item.UID
				pendingImportUID = 0
				generationRecoveryCheckpoint(ctx, item.UID)
			}
			if err := reportProgress.step(ctx); err != nil {
				return err
			}
			return pauseSyncTurnIfBudgetSpent(ctx, progress)
		}
		// finishMailboxTurn performs the durable bookkeeping a folder turn owes
		// after its fetch stops, whether the folder completed or the turn ran out
		// of time. A paused turn passes a context that outlives its budget, so the
		// work it already did survives; the completing turn uses its own.
		finishMailboxTurn := func(ctx context.Context) error {
			if err := searchBatch.Flush(ctx); err != nil {
				return err
			}
			classificationBatch.Flush(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := completionBatch.Flush(ctx); err != nil {
				return err
			}
			if pendingImportUID > lastUIDs[mailboxName] {
				generationRecoveryPhase(ctx, "sqlite-checkpoint", "")
				if err := s.Store.UpdateMailboxLastUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
					pendingImportUID, planned.Status.UIDValidity); err != nil {
					return err
				}
				lastUIDs[mailboxName] = pendingImportUID
				generationRecoveryCheckpoint(ctx, pendingImportUID)
				pendingImportUID = 0
			}
			return nil
		}
		generationSnapshotRecovery := generationRebuildPending &&
			generationRecoverySnapshot.UIDValidity == planned.Status.UIDValidity &&
			generationRecoverySnapshot.UIDNext > 0
		generationRecoveryComplete := true
		if generationSnapshotRecovery {
			log.Printf("recover mailbox generation batch user_id=%d account_id=%d mailbox=%q after_uid=%d snapshot_uids=%d limit=%d",
				userID, account.ID, mailbox.Name, mailboxLastUIDAtStart, len(generationRecoverySnapshot.UIDs),
				mailboxGenerationRecoveryBatchSize)
			refreshNewest := func(final bool) error {
				_, fatalErr, fetchErr := s.prewarmPendingMailboxGeneration(ctx, userID, account, mailbox,
					planned.Status.UIDValidity, prewarmHandle, nil)
				if fatalErr != nil {
					return fatalErr
				}
				if fetchErr == nil {
					return nil
				}
				if final || ctx.Err() != nil || errors.Is(fetchErr, context.Canceled) {
					return fetchErr
				}
				log.Printf("refresh prewarm mailbox generation user_id=%d account_id=%d mailbox=%s: %v",
					userID, account.ID, mailbox.Name, fetchErr)
				return nil
			}
			generationRecoveryComplete, err = s.fetchMailboxGenerationSnapshotBatch(ctx, account, mailbox,
				mailboxLastUIDAtStart, planned.Status.UIDValidity, generationRecoverySnapshot,
				handleFetchedItem, refreshNewest)
			if err == nil {
				log.Printf("recover mailbox generation batch complete user_id=%d account_id=%d mailbox=%q checkpoint_uid=%d final=%t",
					userID, account.ID, mailbox.Name, lastUIDs[mailboxName], generationRecoveryComplete)
			}
		} else {
			err = fetchFromMailbox(handleFetchedItem, func(handle func(FetchedMessage) error) error {
				return s.fetchMailboxForGeneration(ctx, account, mailboxName, mailboxLastUIDAtStart,
					planned.Status.UIDValidity, handle)
			})
		}
		if err != nil {
			if !syncTurnPausedWithProgress(ctx, progress, err) {
				// An unfinished generation rebuild keeps reporting its error: the
				// recovery worker times its next attempt by it.
				if !generationRebuildPending && turn.isolate(ctx, mailboxName, err, progress.MessagesStored > storedBefore) {
					// What arrived before the failure is mirrored; its documents and
					// checkpoint belong with it, or the next attempt fetches it again.
					if finishErr := finishMailboxTurn(ctx); finishErr != nil {
						status = "failed"
						errText = finishErr.Error()
						return run, finishErr
					}
					// Mail deleted or moved elsewhere still leaves the reader's list
					// while the folder's bodies cannot be fetched.
					s.reconcileMailboxInTurn(ctx, userID, account, mailbox, planned, options)
					reportProgress.commit(ctx)
					continue
				}
				status = "failed"
				errText = err.Error()
				return run, err
			}
			// The turn ran out of time, not out of health. Commit what it mirrored
			// on a context that outlives the spent budget, then report a pause so
			// the caller resumes this folder instead of recording a failed sync.
			paused = true
			s.recordMailboxSyncSuccess(userID, account.ID, mailboxName)
			finishCtx, cancelFinish := finishPausedTurnContext(ctx)
			if finishErr := finishMailboxTurn(finishCtx); finishErr != nil {
				cancelFinish()
				paused = false
				status = "failed"
				errText = finishErr.Error()
				return run, finishErr
			}
			progress.CurrentMailbox = mailboxName
			progress.CurrentUID = lastUIDs[mailboxName]
			reportProgress.commit(finishCtx)
			cancelFinish()
			log.Printf("sync user_id=%d account_id=%d mailbox=%q paused on its turn budget: seen=%d stored=%d skipped=%d checkpoint_uid=%d cancelled_mid_fetch=%t",
				userID, account.ID, mailboxName, progress.MessagesSeen, progress.MessagesStored,
				progress.MessagesSkipped, lastUIDs[mailboxName], ctx.Err() != nil)
			return run, ErrSyncTurnPaused
		}
		if err := finishMailboxTurn(ctx); err != nil {
			status = "failed"
			errText = err.Error()
			return run, err
		}
		if generationRebuildPending && !generationRecoveryComplete {
			// The checkpoint and index batch are durable. End this scheduler turn
			// without finalizing the marker so another account can run before the
			// next bounded history batch.
			progress.CurrentMailbox = mailboxName
			progress.CurrentUID = lastUIDs[mailboxName]
			s.recordMailboxSyncSuccess(userID, account.ID, mailboxName)
			if err := reportProgress.commit(ctx); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			continue
		}
		// Ordinary IMAP sync only indexes the messages it fetches. An exact
		// Bleve/SQLite audit can require a remote raw-message fetch for old mail,
		// so it is deliberately an explicit folder or account reindex task rather
		// than surprise background work after an upgrade or restart.
		if options.deferOrdinaryMaintenanceNow() {
			log.Printf("defer mailbox metadata reconciliation user_id=%d account_id=%d mailbox=%q reason=mailbox-generation-recovery",
				userID, account.ID, mailboxName)
		} else {
			// Flag sync is what the size limit is actually about: it searches the
			// whole folder twice and then writes a flag for every local message
			// outside each answer.
			if s.shouldSyncInlineMetadata(planned) {
				if err := s.syncMailboxReadFlags(ctx, userID, account, mailbox); err != nil {
					log.Printf("sync seen flags user_id=%d mailbox=%s: %v", userID, mailboxName, err)
				}
				if err := s.syncMailboxStarFlags(ctx, userID, account, mailbox); err != nil {
					log.Printf("sync flagged flags user_id=%d mailbox=%s: %v", userID, mailboxName, err)
				}
			} else {
				log.Printf("defer large-folder flag sync user_id=%d mailbox=%s messages=%d threshold=%d",
					userID, mailboxName, planned.Status.Messages, inlineMetadataSyncLimit)
			}
			// Reconciliation is not deferred with it. Skipping a flag sync leaves a
			// read mark stale; skipping this leaves mail the server no longer has on
			// the reader's screen, and nothing else ever removes it — a large folder
			// used to keep every message deleted elsewhere, forever.
			s.reconcileMailboxInTurn(ctx, userID, account, mailbox, planned, options)
		}
		if planned.Status.UIDValidity > 0 {
			if err := s.Store.FinalizeMailboxGenerationRebuild(ctx, userID, account.ID, mailbox.ID, planned.Status.UIDValidity); err != nil {
				status = "failed"
				errText = err.Error()
				return run, err
			}
			if generationRebuildPending && s.ScheduleInboxArrival != nil {
				restoredArrivalDue, dueErr := s.Store.NextPendingInboxArrivalDue(ctx, userID, account.ID)
				if dueErr != nil && !store.IsNotFound(dueErr) {
					status = "failed"
					errText = dueErr.Error()
					return run, dueErr
				}
				if dueErr == nil {
					s.ScheduleInboxArrival(userID, account.ID, restoredArrivalDue)
				}
			}
			if generationRebuildPending && s.NotifyRestoredState != nil {
				s.NotifyRestoredState(userID)
			}
		}
		progress.MailboxesDone++
		s.recordMailboxSyncSuccess(userID, account.ID, mailboxName)
		progress.CurrentMailbox = mailboxName
		progress.CurrentUID = lastUIDs[mailboxName]
		reportProgress.commit(ctx)
		// Blob cleanup is durable derived maintenance. Drain only a small batch
		// after current mail and its checkpoint are visible; a large generation
		// reset must not spend minutes deleting old cache entries before the
		// newest page can render.
		if !options.deferOrdinaryMaintenanceNow() {
			if err := s.cleanupMailboxGenerationBlobs(ctx, userID, account.ID, mailbox.ID,
				mailboxGenerationBlobCleanupBatchSize); err != nil && ctx.Err() == nil {
				log.Printf("defer mailbox generation blob cleanup user_id=%d account_id=%d mailbox=%s: %v",
					userID, account.ID, mailboxName, err)
			}
		}
	}
	return run, nil
}

// joinRunNotes puts what one run has to say into its single text.
func joinRunNotes(notes ...string) string {
	kept := notes[:0:0]
	for _, note := range notes {
		if note != "" {
			kept = append(kept, note)
		}
	}
	return strings.Join(kept, " ")
}

// reconcileMailboxInTurn removes the local mail the server no longer has, on the
// pace the folder's size allows. It runs for a folder whose fetch failed as well
// as for one that completed.
func (s *Service) reconcileMailboxInTurn(ctx context.Context, userID int64, account store.MailAccount,
	mailbox store.Mailbox, planned MailboxPlan, options syncAccountOptions,
) {
	if options.deferOrdinaryMaintenanceNow() {
		log.Printf("defer mailbox reconciliation user_id=%d account_id=%d mailbox=%q reason=mailbox-generation-recovery",
			userID, account.ID, mailbox.Name)
		return
	}
	since, due := s.mailboxReconcileDue(userID, mailbox, planned)
	if !due {
		log.Printf("skip mailbox reconciliation user_id=%d mailbox=%s messages=%d reconciled_ago=%s interval=%s",
			userID, mailbox.Name, planned.Status.Messages, since.Round(time.Second), largeMailboxReconcileInterval)
		return
	}
	if err := s.reconcileMailboxUIDs(ctx, userID, account, mailbox, nil); err != nil {
		log.Printf("reconcile mailbox user_id=%d mailbox=%s: %v", userID, mailbox.Name, err)
		return
	}
	s.recordMailboxReconciled(userID, mailbox)
}

func requestedMailboxSet(names []string) map[string]bool {
	out := map[string]bool{}
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "" {
			out[name] = true
		}
	}
	return out
}

type uidBatchFetcher interface {
	FetchUIDs(ctx context.Context, account store.MailAccount, mailbox string, uids []uint32, handle func(FetchedMessage) error) error
}

// repairRequestedIncompleteMailbox handles the explicit "Sync now" repair case.
// If local rows are missing but the UID checkpoint says there are no newer
// messages, a normal incremental sync cannot fill the gap. Instead of resetting
// the checkpoint and downloading every body again, this compares the remote UID
// list to local UIDs and fetches only the missing bodies.
func (s *Service) repairRequestedIncompleteMailbox(ctx context.Context, userID int64, account store.MailAccount, mailbox store.Mailbox, plan MailboxPlan, requested bool, runID int64, progress *store.SyncProgress) (MailboxPlan, bool, error) {
	if !requested || plan.Status.Messages == 0 {
		return plan, false, nil
	}
	localUIDs, err := s.Store.MessageUIDsForMailbox(ctx, userID, account.ID, mailbox.ID)
	if err != nil {
		return plan, false, err
	}
	remoteCount := int(plan.Status.Messages)
	if remoteCount > 0 && len(localUIDs) >= remoteCount && plan.Pending == 0 {
		return plan, false, nil
	}
	var remoteUIDs []uint32
	// Repair may only download what the account's sync start date allows.
	// remoteUIDs stays the full list because the UID checkpoint below has to
	// clear pre-cutoff messages that will never be fetched.
	var fetchableUIDs []uint32
	var snapshotUIDValidity uint32
	expectedUIDValidity := plan.Status.UIDValidity
	if expectedUIDValidity == 0 && mailbox.UIDValidity > 0 && mailbox.UIDValidity <= int64(^uint32(0)) {
		expectedUIDValidity = uint32(mailbox.UIDValidity)
	}
	if snapshotFetcher, ok := s.Fetcher.(MailboxUIDSnapshotFetcher); ok {
		snapshot, err := snapshotFetcher.SnapshotMailboxUIDs(ctx, account, mailbox.Name)
		if err != nil {
			return plan, false, mailboxRemoteFailure(err)
		}
		if snapshot.UIDValidity == 0 || snapshot.UIDNext == 0 {
			return plan, false, errors.New("mailbox repair snapshot is missing UIDVALIDITY or UIDNEXT")
		}
		if plan.Status.UIDValidity == 0 || snapshot.UIDValidity != plan.Status.UIDValidity || mailbox.UIDValidity <= 0 || int64(snapshot.UIDValidity) != mailbox.UIDValidity {
			return plan, false, errors.New("mailbox generation changed while preparing sparse repair")
		}
		for _, uid := range snapshot.UIDs {
			if uid == 0 || uid >= snapshot.UIDNext {
				return plan, false, errors.New("mailbox repair snapshot contains a UID outside its UIDNEXT boundary")
			}
		}
		remoteUIDs = snapshot.UIDs
		fetchableUIDs = snapshot.Fetchable()
		snapshotUIDValidity = snapshot.UIDValidity
		expectedUIDValidity = snapshot.UIDValidity
	} else {
		// Legacy fake/plugin fetchers do not expose a same-session generation
		// snapshot. Production imapclient.Fetcher always uses the branch above.
		var err error
		remoteUIDs, err = s.Fetcher.UIDs(ctx, account, mailbox.Name)
		if err != nil {
			return plan, false, mailboxRemoteFailure(err)
		}
		fetchableUIDs = remoteUIDs
	}
	missing := missingRemoteUIDs(fetchableUIDs, localUIDs)
	highestRemoteUID := maxUID(remoteUIDs)
	if progress != nil {
		progress.MessagesTotal += len(missing) - plan.Pending
		if progress.MessagesTotal < progress.MessagesSeen {
			progress.MessagesTotal = progress.MessagesSeen
		}
		progress.CurrentMailbox = mailbox.Name
		progress.CurrentUID = plan.LastUID
		if err := s.updateSyncProgress(ctx, userID, runID, *progress); err != nil {
			return plan, false, err
		}
	}
	if len(missing) == 0 {
		if highestRemoteUID > plan.LastUID {
			if err := s.Store.UpdateMailboxLastUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
				highestRemoteUID, expectedUIDValidity); err != nil {
				return plan, false, err
			}
			plan.LastUID = highestRemoteUID
		}
		plan.Pending = 0
		return plan, true, nil
	}
	log.Printf("repair incomplete mailbox user_id=%d account_id=%d mailbox=%s local=%d remote=%d fetchable=%d missing=%d last_uid=%d uidnext=%d", userID, account.ID, mailbox.Name, len(localUIDs), len(remoteUIDs), len(fetchableUIDs), len(missing), plan.LastUID, plan.Status.UIDNext)

	classifiers, storedHooks, err := s.postStorePluginHooks(ctx)
	if err != nil {
		return plan, false, err
	}
	searchBatch := newFetchedSearchIndexBatch(s)
	classificationBatch := newMessageClassificationBatch(s, classifiers)
	completionBatch := newMessageImportCompletionBatch(s, userID)
	// A first mirror of a large folder is one sparse repair of every missing UID,
	// which no bounded turn can finish. Count what this turn mirrored so it can
	// stop cleanly; the next turn recomputes a smaller missing set from the rows
	// that are now local. The mailbox checkpoint deliberately stays where it is
	// until the repair completes, because it is also the baseline that separates
	// new arrivals from mirrored history.
	var repairHandled int
	// A sparse repair walks every UID the folder is missing and steps over the
	// ones another turn already mirrored. Reporting each of those steps costs a
	// row write and a broadcast before the message itself costs anything, so the
	// tally is paced here the same way the ordinary fetch paces its own.
	reportRepair := s.syncProgressReporter(userID, runID, progress)
	storeRepaired := func(item FetchedMessage) error {
		if item.Mailbox == "" {
			item.Mailbox = mailbox.Name
		}
		if item.InternalDate.IsZero() {
			item.InternalDate = time.Now().UTC()
		}
		if item.Size == 0 {
			item.Size = int64(len(item.Raw))
		}
		if progress != nil {
			progress.MessagesSeen++
			progress.CurrentMailbox = item.Mailbox
			progress.CurrentUID = item.UID
		}
		exists, err := s.Store.MessageExistsByUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
			item.UID, expectedUIDValidity)
		if err != nil {
			return err
		}
		if exists {
			if progress != nil {
				if shouldNotifyNewMail(mailbox, plan.LastUID, item) {
					msg, err := s.Store.GetMessageByUID(ctx, userID, account.ID, mailbox.ID, item.UID)
					if err != nil {
						return err
					}
					if err := s.recordInboxArrival(ctx, userID, runID, msg, item, progress); err != nil {
						return err
					}
				}
				progress.MessagesSkipped++
				return reportRepair.step(ctx)
			}
			return nil
		}
		msg, parsed, pendingIndex, err := s.storeFetchedMessage(ctx, userID, account, mailbox, item, true)
		if err != nil {
			return err
		}
		completionBatch.Add(msg.ID)
		if err := searchBatch.Add(ctx, pendingIndex); err != nil {
			return err
		}
		classificationBatch.Add(msg, parsed)
		if searchBatch.Empty() {
			classificationBatch.Flush(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(storedHooks) == 0 {
				if err := completionBatch.Flush(ctx); err != nil {
					return err
				}
			}
		}
		if len(storedHooks) > 0 {
			if err := searchBatch.Flush(ctx); err != nil {
				return err
			}
			classificationBatch.Flush(ctx)
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.importStoredMessageHooks(ctx, storedHooks, msg, mailbox); err != nil {
				return err
			}
			if err := completionBatch.Flush(ctx); err != nil {
				return err
			}
		}
		notifyNewMail := shouldNotifyNewMail(mailbox, plan.LastUID, item)
		if !notifyNewMail && shouldCancelSnoozeForNewMessage(mailbox, plan.LastUID, item) {
			if _, err := s.Store.CancelSnoozeForNewMessage(ctx, userID, msg); err != nil {
				return err
			}
		}
		if progress != nil {
			progress.MessagesStored++
			if notifyNewMail {
				if err := s.recordInboxArrival(ctx, userID, runID, msg, item, progress); err != nil {
					return err
				}
			}
			if err := reportRepair.step(ctx); err != nil {
				return err
			}
		}
		return nil
	}
	handle := func(item FetchedMessage) error {
		if err := storeRepaired(item); err != nil {
			return err
		}
		repairHandled++
		if syncTurnBudgetSpent(ctx) {
			return errSyncTurnBudgetSpent
		}
		return nil
	}
	finishRepairBatches := func(ctx context.Context) error {
		if err := searchBatch.Flush(ctx); err != nil {
			return err
		}
		classificationBatch.Flush(ctx)
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := completionBatch.Flush(ctx); err != nil {
			return err
		}
		// Whatever the pace withheld belongs with the batches this commits: the
		// messages are mirrored, so the tally that says so has to be durable too.
		if progress == nil {
			return nil
		}
		return reportRepair.commit(ctx)
	}
	// handleRepairFetchError commits what a bounded turn mirrored before it ran
	// out of time, on a context that outlives the spent budget. Committing the
	// batches is what makes those messages count as mirrored, so the next turn
	// skips them instead of downloading them again. A turn that mirrored nothing
	// has nothing to keep and reports its failure unchanged rather than asking to
	// be rescheduled at once.
	handleRepairFetchError := func(fetchErr error) (MailboxPlan, bool, error) {
		if repairHandled == 0 {
			return plan, false, fetchErr
		}
		if !syncTurnPaused(ctx, fetchErr) {
			if ctx.Err() == nil && isMailboxRemoteFailure(fetchErr) {
				if err := finishRepairBatches(ctx); err != nil {
					return plan, false, err
				}
			}
			return plan, false, fetchErr
		}
		finishCtx, cancelFinish := finishPausedTurnContext(ctx)
		defer cancelFinish()
		if err := finishRepairBatches(finishCtx); err != nil {
			return plan, false, err
		}
		log.Printf("repair incomplete mailbox paused user_id=%d account_id=%d mailbox=%s handled=%d missing=%d last_uid=%d cancelled_mid_fetch=%t",
			userID, account.ID, mailbox.Name, repairHandled, len(missing), plan.LastUID, ctx.Err() != nil)
		return plan, false, fetchErr
	}
	if err := fetchFromMailbox(handle, func(handle func(FetchedMessage) error) error {
		if snapshotUIDValidity > 0 {
			return s.fetchUIDsForGeneration(ctx, account, mailbox.Name, missing, snapshotUIDValidity, handle)
		}
		if batchFetcher, ok := s.Fetcher.(uidBatchFetcher); ok {
			return batchFetcher.FetchUIDs(ctx, account, mailbox.Name, missing, handle)
		}
		for _, uid := range missing {
			item, err := s.Fetcher.FetchMessage(ctx, account, mailbox.Name, uid)
			if err == nil {
				err = handle(item)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return handleRepairFetchError(err)
	}
	if err := finishRepairBatches(ctx); err != nil {
		return plan, false, err
	}
	if highestRemoteUID > plan.LastUID {
		if err := s.Store.UpdateMailboxLastUIDForGeneration(ctx, userID, account.ID, mailbox.ID,
			highestRemoteUID, expectedUIDValidity); err != nil {
			return plan, false, err
		}
		plan.LastUID = highestRemoteUID
	}
	plan.Pending = 0
	return plan, true, nil
}

func missingRemoteUIDs(remoteUIDs, localUIDs []uint32) []uint32 {
	local := make(map[uint32]bool, len(localUIDs))
	for _, uid := range localUIDs {
		if uid != 0 {
			local[uid] = true
		}
	}
	seen := map[uint32]bool{}
	out := make([]uint32, 0)
	for _, uid := range remoteUIDs {
		if uid == 0 || local[uid] || seen[uid] {
			continue
		}
		seen[uid] = true
		out = append(out, uid)
	}
	return out
}

func maxUID(uids []uint32) uint32 {
	var max uint32
	for _, uid := range uids {
		if uid > max {
			max = uid
		}
	}
	return max
}

// planMailboxes makes progress meaningful before the first message arrives.
// IMAP STATUS is cheap compared with fetching bodies, and UIDNEXT lets us
// estimate remaining work per folder without mutating the remote mailbox.
func (s *Service) planMailboxes(ctx context.Context, account store.MailAccount, names []string, lastUIDs map[string]uint32, heartbeat func(string)) ([]MailboxPlan, []string, error) {
	plans := make([]MailboxPlan, 0, len(names))
	var kept []string
	lost := 0
	for _, name := range names {
		if heartbeat != nil {
			heartbeat(name)
		}
		status, err := s.Fetcher.MailboxStatus(ctx, account, name)
		if err != nil {
			if IsMailboxGone(err) {
				// A folder job carries a name, not an account: one name is asked
				// of every account the user has, and a name only one of them has
				// -- "[Gmail]/Gesendet" next to three plain IMAP hosts -- is
				// refused by the rest. Failing the run on that refusal reported
				// every other account as broken, every poll, over a folder they
				// were never going to have; and the folders behind it in the
				// plan were not visited at all. So the account skips what it
				// does not have and syncs what it does.
				if !s.forgetMissingMailbox(ctx, account, name) {
					kept = append(kept, name)
				}
				continue
			}
			err = mailboxRemoteFailure(fmt.Errorf("read IMAP status for mailbox %q: %w", name, err))
			plans = append(plans, MailboxPlan{Name: name, LastUID: lastUIDs[name], StatusErr: err})
			if ctx.Err() != nil || !isMailboxRemoteFailure(err) {
				return plans, kept, err
			}
			if ClassifyRemoteError(err) != RemoteErrorTransient {
				lost = 0
				continue
			}
			// The turn ends at the last of these (mailboxTurn.isolate), so
			// asking on would only log in once more for every folder left.
			if lost++; lost == lostConnectionFolders {
				return plans, kept, nil
			}
			continue
		}
		lost = 0
		pending := 0
		if status.UIDNext > 0 {
			highest := status.UIDNext - 1
			if highest > lastUIDs[name] {
				pending = int(highest - lastUIDs[name])
			}
		}
		plans = append(plans, MailboxPlan{Name: name, Status: status, LastUID: lastUIDs[name], Pending: pending})
	}
	return plans, kept, nil
}

// forgetMissingMailbox drops the local row a skipped folder left behind. The
// name reached this account from another one's folder list and was recorded
// here before any server was asked about it, which is how folders belonging to
// one account came to be listed under all of them. Only a row that never held a
// message and never had a status read survives that check, so nothing a server
// once answered for is removed; a folder still on its own account keeps its row
// there, because this only runs for the account that was refused.
//
// It reports whether the folder left nothing behind here, which is what tells
// the two reasons for a refusal apart: a name that was never this account's
// leaves no row and is nobody's problem, while a row that survives held mail or
// had a status read for it once, so this account really did have the folder and
// the server no longer does. Only the second is worth telling the user about.
func (s *Service) forgetMissingMailbox(ctx context.Context, account store.MailAccount, name string) bool {
	deleted, err := s.Store.DeleteUnsyncedMailbox(ctx, account.UserID, account.ID, name)
	if err != nil {
		// Which of the two this is would have come from the statement that just
		// failed, so it is logged and nothing is claimed about the folder.
		log.Printf("forget missing mailbox user_id=%d account_id=%d mailbox=%q: %v",
			account.UserID, account.ID, name, err)
		return true
	}
	if deleted {
		log.Printf("skip mailbox user_id=%d account_id=%d mailbox=%q reason=not-on-server row_removed=true",
			account.UserID, account.ID, name)
		return true
	}
	if _, err := s.Store.GetMailbox(ctx, account.UserID, account.ID, name); err != nil {
		if !store.IsNotFound(err) {
			log.Printf("read skipped mailbox user_id=%d account_id=%d mailbox=%q: %v",
				account.UserID, account.ID, name, err)
		}
		return true
	}
	log.Printf("skip mailbox user_id=%d account_id=%d mailbox=%q reason=not-on-server row_kept=true",
		account.UserID, account.ID, name)
	return false
}

// syncRunProgressInterval bounds how often a run publishes the tally it keeps
// per message. It is short enough that the sidebar and settings indicators still
// move while a run works, and long enough that reporting the work cannot come to
// cost more than doing it.
const syncRunProgressInterval = 500 * time.Millisecond

// syncProgressReporter paces a run's progress writes. It holds the run's own
// progress value rather than a copy, so a paced step and a committed boundary
// always publish the same tally.
type syncProgressReporter struct {
	service  *Service
	userID   int64
	runID    int64
	progress *store.SyncProgress
	last     time.Time
}

func (s *Service) syncProgressReporter(userID, runID int64, progress *store.SyncProgress) *syncProgressReporter {
	return &syncProgressReporter{service: s, userID: userID, runID: runID, progress: progress, last: time.Now()}
}

// step publishes one message's worth of progress if the pace allows. What it
// skips is never lost: the tally is cumulative, and the next write carries it.
func (r *syncProgressReporter) step(ctx context.Context) error {
	if time.Since(r.last) < syncRunProgressInterval {
		return nil
	}
	return r.commit(ctx)
}

// commit publishes the run's progress now, whatever the pace says.
func (r *syncProgressReporter) commit(ctx context.Context) error {
	r.last = time.Now()
	return r.service.updateSyncProgress(ctx, r.userID, r.runID, *r.progress)
}

// failSyncRunInit best-effort finalizes a sync run whose worker never started
// because setting up its initial progress failed. Without this the row
// CreateSyncRun already inserted stays "running" until stale-run recovery
// notices it, which can be far later than a request that failed synchronously
// -- and unlike the recovery sweep, this runs immediately and names the real
// cause instead of a generic "stopped making progress" message.
//
// It uses a background context deliberately: the request context that failed
// the initial write is often the same one this finalization would otherwise
// inherit, and a context already broken that way must not also block marking
// the run failed.
func (s *Service) failSyncRunInit(userID, runID int64, progress store.SyncProgress, initErr error) {
	if err := s.Store.FinishSyncRun(context.Background(), userID, runID, "failed", progress, initErr.Error()); err != nil {
		log.Printf("finalize sync run after failed init user_id=%d run_id=%d: %v", userID, runID, err)
	}
}

// updateSyncProgress persists a progress snapshot and immediately notifies the
// event hub, which is what drives the sidebar and settings sync indicators.
func (s *Service) updateSyncProgress(ctx context.Context, userID, runID int64, progress store.SyncProgress) error {
	generationRecoveryPhase(ctx, "sqlite-sync-progress", "")
	if err := s.Store.UpdateSyncRunProgress(ctx, userID, runID, progress); err != nil {
		return err
	}
	s.notifyProgress(userID)
	return nil
}

// recordMailboxStatus keeps remote counters separate from local/indexed counters
// so the UI can tell "known remotely" from "mirrored locally".
func (s *Service) recordMailboxStatus(ctx context.Context, userID int64, mailbox store.Mailbox, status MailboxStatus) {
	if status.UIDNext == 0 && status.Messages == 0 && status.Unseen == 0 && status.UIDValidity == 0 {
		return
	}
	if status.UIDValidity == 0 {
		return
	}
	var err error
	switch {
	case mailbox.UIDValidity == 0:
		err = s.Store.InitializeMailboxRemoteStatus(ctx, userID, mailbox.AccountID, mailbox.ID,
			int(status.Messages), int(status.Unseen), status.UIDNext, status.UIDValidity)
	case mailbox.UIDValidity == int64(status.UIDValidity):
		err = s.Store.UpdateMailboxRemoteStatusForGeneration(ctx, userID, mailbox.AccountID, mailbox.ID,
			int(status.Messages), int(status.Unseen), status.UIDNext, status.UIDValidity)
	default:
		log.Printf("skip mailbox status from unproven generation user_id=%d account_id=%d mailbox=%s cached_uidvalidity=%d remote_uidvalidity=%d",
			userID, mailbox.AccountID, mailbox.Name, mailbox.UIDValidity, status.UIDValidity)
		return
	}
	if errors.Is(err, store.ErrMailboxGenerationChanged) {
		log.Printf("skip mailbox status after concurrent generation change user_id=%d account_id=%d mailbox=%s remote_uidvalidity=%d",
			userID, mailbox.AccountID, mailbox.Name, status.UIDValidity)
		return
	}
	if err != nil {
		log.Printf("store mailbox status user_id=%d mailbox=%s: %v", userID, mailbox.Name, err)
	}
}

// mailboxReconcileKey identifies one tenant's folder in the reconciliation clock.
type mailboxReconcileKey struct {
	userID    int64
	mailboxID int64
}

// shouldSyncInlineMetadata avoids the expensive full-mailbox flag searches on
// very large folders; those folders still get new-message fetches incrementally,
// and they are still reconciled — see mailboxReconcileDue.
func (s *Service) shouldSyncInlineMetadata(plan MailboxPlan) bool {
	return plan.Status.Messages == 0 || plan.Status.Messages <= inlineMetadataSyncLimit
}

// mailboxReconcileDue decides whether this turn pays for the folder's UID
// listing. A folder small enough for inline metadata pays it every turn, as it
// always has. A larger one pays it on an interval instead: the listing is one
// command, but it returns every UID the folder holds and is compared against
// every row the mirror holds, which is not something to repeat on every poll of
// a fifty-thousand-message folder. The second result is how long ago it last
// ran, for the log line that says why this turn skipped it.
func (s *Service) mailboxReconcileDue(userID int64, mailbox store.Mailbox, plan MailboxPlan) (time.Duration, bool) {
	if s.shouldSyncInlineMetadata(plan) {
		return 0, true
	}
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	last, seen := s.lastReconciled[mailboxReconcileKey{userID: userID, mailboxID: mailbox.ID}]
	if !seen {
		return 0, true
	}
	since := time.Since(last)
	return since, since >= largeMailboxReconcileInterval
}

func (s *Service) recordMailboxReconciled(userID int64, mailbox store.Mailbox) {
	s.reconcileMu.Lock()
	defer s.reconcileMu.Unlock()
	if s.lastReconciled == nil {
		s.lastReconciled = map[mailboxReconcileKey]time.Time{}
	}
	s.lastReconciled[mailboxReconcileKey{userID: userID, mailboxID: mailbox.ID}] = time.Now()
}
func (s *Service) notify(userID int64) {
	if s.Notify != nil {
		s.Notify(userID)
	}
}

func (s *Service) notifyProgress(userID int64) {
	if s.NotifyProgress != nil {
		s.NotifyProgress(userID)
		return
	}
	s.notify(userID)
}
