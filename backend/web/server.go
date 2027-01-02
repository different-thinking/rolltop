// File overview: HTTP server assembly. It wires store/search/sync dependencies, sessions, security headers, static assets, and route middleware into one handler.

package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"rolltop/backend/auth"
	"rolltop/backend/blob"
	"rolltop/backend/config"
	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/googleauth"
	"rolltop/backend/googlecalendar"
	"rolltop/backend/googlepeople"
	"rolltop/backend/logging"
	"rolltop/backend/m365calendar"
	"rolltop/backend/mailparse"
	"rolltop/backend/microsoftauth"
	"rolltop/backend/plugins"
	"rolltop/backend/remoteimages"
	"rolltop/backend/search"
	"rolltop/backend/smtpclient"
	"rolltop/backend/smtplog"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

const (
	sessionCookie = "mm_session"
	csrfCookie    = "mm_csrf"
)

const (
	mailboxStatusRefreshInterval       = 15 * time.Minute
	mailboxStatusRefreshFailureBackoff = 5 * time.Minute
)

// Options wires concrete dependencies and runtime values into a new HTTP Server.
type Options struct {
	Store      *store.Store
	Blobs      *blob.Store
	Search     *search.Service
	Syncer     *syncer.Service
	SyncRunner *syncer.Runner
	Sender     mailSender
	// SMTPLog is the tail of SMTP conversations the settings page reads. A nil
	// one is replaced with a fresh recorder, and the default sender is built
	// against it.
	SMTPLog   *smtplog.Recorder
	MasterKey []byte
	DataDir   string
	// DatabaseTarget is the connection summary the admin page shows:
	// role@host/database. It is derived from the DSN by pgdsn.Describe and
	// deliberately carries no password.
	DatabaseTarget string
	// DatabaseMaxConns is the configured pool size, shown beside the number of
	// connections the role actually has open.
	DatabaseMaxConns int
	IndexPath        string
	PluginDir        string
	SessionTTL       time.Duration
	CookieSecure     bool
	// PublicURL is the external origin (scheme+host) used to build links in
	// outgoing mail; empty falls back to the request Host header.
	PublicURL string
	// TrustedProxies are the reverse proxies whose X-Forwarded-For is believed.
	TrustedProxies []netip.Prefix
	WebhookToken   string
	// Google carries the validated OAuth client settings from config.Load.
	Google config.GoogleConfig
	// GoogleAuth overrides the manager built from Google. Tests set it to point
	// the OAuth flow at a fake Google.
	GoogleAuth *googleauth.Manager
	// GoogleContacts syncs Google contacts. It is built here when the manager
	// is available so a server assembled by a test gets the same wiring main does.
	GoogleContacts *googlepeople.Syncer
	// GoogleCalendar syncs Google calendars, wired the same way.
	GoogleCalendar *googlecalendar.Syncer
	// Microsoft carries the validated Microsoft 365 app registration.
	Microsoft config.MicrosoftConfig
	// MicrosoftAuth overrides the manager built from Microsoft, for tests.
	MicrosoftAuth *microsoftauth.Manager
	// MicrosoftCalendar syncs Microsoft 365 calendars.
	MicrosoftCalendar *m365calendar.Syncer
	// DisableBackgroundWorkers is used by focused embeddings and tests that
	// explicitly drive scheduler behavior themselves.
	DisableBackgroundWorkers bool
	// Lifetime is the process-scoped context handed to backend plugins so
	// their background workers stop with the server instead of racing the
	// database shutdown. Nil means context.Background.
	Lifetime context.Context
}

// Server owns HTTP handlers, shared services, session settings, event fanout, and lightweight caches.
type Server struct {
	store                     *store.Store
	blobs                     *blob.Store
	search                    *search.Service
	syncer                    *syncer.Service
	syncRunner                *syncer.Runner
	ownedSyncRunnerCancel     context.CancelFunc
	lifetime                  context.Context
	sender                    mailSender
	smtpLog                   *smtplog.Recorder
	smtpTestMu                sync.Mutex
	smtpTestUntil             map[int64]time.Time
	loginGate                 *backoffGate
	passwordResetGate         *backoffGate
	secondFactorGate          *backoffGate
	passwordConfirmGate       *backoffGate
	trustedProxies            []netip.Prefix
	proxyHint                 sync.Once
	masterKey                 []byte
	dataDir                   string
	databaseTarget            string
	databaseMaxConns          int
	indexPath                 string
	pluginDir                 string
	pluginManifests           []plugins.Manifest
	backendPlugins            *plugins.BackendManager
	protectedAPIRoutes        *protectedAPIRouteRegistry
	publicAPIRoutes           *protectedAPIRouteRegistry
	backendLifecycleMu        sync.Mutex
	backendLifecycleClosed    bool
	startedBackendPlugins     map[string]plugins.BackendPlugin
	sessionTTL                time.Duration
	cookieSecure              bool
	publicURL                 string
	webhookToken              string
	googleAuth                *googleauth.Manager
	googleContacts            *googlepeople.Syncer
	googleCalendar            *googlecalendar.Syncer
	microsoftAuth             *microsoftauth.Manager
	microsoftCalendar         *m365calendar.Syncer
	events                    *eventHub
	repeated                  repeatedRequests
	statusMu                  sync.Mutex
	statusRefreshRunning      map[int64]bool
	statusRefreshBlockedUntil map[int64]time.Time
	deletingMu                sync.Mutex
	deletingIMAPAccounts      map[int64]map[int64]bool
	storageMu                 sync.Mutex
	storageCached             map[int64]storageStatsCacheEntry
	volumeUsageMu             sync.Mutex
	volumeUsageCached         volumeUsage
	volumeUsageMeasuring      bool
	mailWarmMu                sync.Mutex
	mailWarmRunning           map[int64]bool
	mailListCache             *mailListCache
	mailCategoryCache         *mailCategoryChromeCache
	attachmentRepairMu        sync.Mutex
	attachmentRepairRunning   map[int64]map[int64]bool
	inlineRepairAttempted     map[int64]map[int64]bool
	senderContactIconMu       sync.Mutex
	senderContactIconCache    map[int64]map[string]senderContactIconCacheEntry
	composeIdentityMu         sync.Mutex
	composeIdentityCache      map[int64]composeIdentityCacheEntry
	webPushDeliveryLocks      sync.Map
	webPushScheduleMu         sync.Mutex
	webPushRunning            map[int64]bool
	webPushDirty              map[int64]bool
	webPushClient             *http.Client
	webPushSend               webPushSendFunc
	webPushRetryDelay         func(int) time.Duration
	snoozePushScheduleMu      sync.Mutex
	snoozePushRunning         map[int64]bool
	snoozePushDirty           map[int64]bool
	snoozeSchedulerWake       chan struct{}
	calendarPushScheduleMu    sync.Mutex
	calendarPushRunning       map[int64]bool
	calendarPushDirty         map[int64]bool
	tripPushScheduleMu        sync.Mutex
	tripPushRunning           map[int64]bool
	tripPushDirty             map[int64]bool
	calendarImports           calendarImports
	calendarReminderWake      chan struct{}
	// calendarReminderDirty names the users whose calendars changed since the
	// reminder loop last looked, so a wake re-reads them alone rather than
	// everybody; see notifyCalendarChanged.
	calendarReminderDirtyMu sync.Mutex
	calendarReminderDirty   map[int64]bool
	retentionSchedulerWake  chan struct{}
	startedAt               time.Time
}

type contextKey string

const userContextKey contextKey = "current-user"

// sessionErrorContextKey carries a session-lookup store failure through the
// request so that only routes which actually need the session answer 503;
// static assets, login, setup, and logout keep working during a store outage.
const sessionErrorContextKey contextKey = "session-lookup-error"

type currentUser struct {
	User         store.User
	SessionHash  string
	SessionToken string
	// SignedInAt is when this session began.
	SignedInAt time.Time
}

type mailSender interface {
	Send(ctx context.Context, account store.MailAccount, msg smtpclient.Message) ([]byte, error)
	// Verify performs the login half of a send and reports the recorded
	// session, so the settings page can answer "does this server work" without
	// asking the reader to send a message to somebody.
	Verify(ctx context.Context, account store.MailAccount) (int64, error)
}

type viewData struct {
	Mailboxes      []store.MailboxSummary
	LatestSyncRun  *store.SyncRun
	ActiveSyncRuns []store.SyncRun
	// UnfinishedMoveRun is the newest move that ended leaving messages behind,
	// reported separately because it cannot be recovered from LatestSyncRun: a
	// finished move immediately queues the mailbox refresh that supersedes it.
	UnfinishedMoveRun *store.SyncRun
	SyncRunning       bool
}

type threadMessageView struct {
	Message            store.MessageRecord
	Attachments        []store.Attachment
	InlineAttachments  []store.Attachment
	HeaderDetails      []messageHeaderDetail
	SecurityIndicators messageSecurityIndicators
	// SenderVerified says the receiving server proved the From domain; see
	// senderDomainVerified.
	SenderVerified           bool
	OneClickUnsub            bool
	OneClickSentAt           time.Time
	AttachmentMatches        []string
	AttachmentContentMatched bool
	AttachmentMatchTerms     []string
	SenderName               string
	SenderEmail              string
	SenderInitial            string
	RecipientLine            string
	Snippet                  string
	DisplayBodyHTML          string
	DisplayBodyText          string
	HasHiddenQuoted          bool
	HasDisplayBody           bool
	BodyPreviewOnly          bool
	HasRemoteImages          bool
	ImagesAllowed            bool
	// ImageTrustRefused says trusting the sender shows no images here: the
	// receiving server reported that the mail is not from its From domain.
	ImageTrustRefused bool
	ImageBlockRules   []string
	Expanded          bool
	CanReplyAll       bool
	// CopyIDs names every physical row this drawn message stands for, itself
	// included, and is empty unless another copy of the same mail was hidden
	// behind it. Marking the drawn message unread has to reach all of them.
	CopyIDs []int64
	// FolderCopyIDs names those of them that sit in the drawn row's own folder,
	// and is empty unless that is more than one. Moving the drawn message has to
	// take all of them along.
	FolderCopyIDs []int64
	// HasCalendar says the message carries a calendar object -- an invitation
	// -- which the client reads from /api/messages/:id/calendar.
	HasCalendar bool
}

type conversationView struct {
	Message    store.MessageRecord
	MessageIDs []int64
	// MessageAccountIDs is parallel to MessageIDs: entry i names the account
	// holding message i, so a row spanning accounts can be filed one account's
	// folder at a time.
	MessageAccountIDs        []int64
	StarredMessageID         int64
	Participants             string
	RecipientParticipants    string
	Count                    int
	IsRead                   bool
	HasAttachments           bool
	AttachmentNames          []string
	AttachmentMatches        []string
	AttachmentContentMatched bool
	Snippet                  string
	MatchTerms               []string
	MatchFields              []string
	MatchQueryTerms          []string
	SnoozedUntil             time.Time
	// ListDate is the instant the mailbox queries actually sort a row by:
	// max(snooze return time, message date). A message coming back from a
	// snooze sorts by its return time while still showing its own date, so a
	// client grouping rows into date sections has to group by this and not by
	// the message date, or its sections break sequence.
	ListDate    time.Time
	CanReplyAll bool
}

type composeForm struct {
	To                   string                      `json:"to"`
	Cc                   string                      `json:"cc"`
	Bcc                  string                      `json:"bcc"`
	Subject              string                      `json:"subject"`
	Body                 string                      `json:"body"`
	BodyHTML             string                      `json:"body_html"`
	DraftMessageID       int64                       `json:"draft_message_id"`
	InReplyToID          int64                       `json:"in_reply_to_id"`
	FromIdentityID       int64                       `json:"from_identity_id"`
	AvailableAttachments []composeExistingAttachment `json:"available_attachments,omitempty"`
	IncludeAttachmentIDs []int64                     `json:"include_attachment_ids,omitempty"`
	ForwardAttachmentID  int64                       `json:"forward_attachment_message_id,omitempty"`
	ForwardAttachment    *composeExistingAttachment  `json:"forward_attachment,omitempty"`
	Attachments          []composeAttachment         `json:"attachments,omitempty"`
	SecurityEncrypted    bool                        `json:"pgp_encrypted,omitempty"`
	SecuritySigned       bool                        `json:"pgp_signed,omitempty"`
	SecurityMIME         bool                        `json:"pgp_mime,omitempty"`
	SecuritySignature    string                      `json:"pgp_signature,omitempty"`
	AttachPublicKey      bool                        `json:"attach_public_key,omitempty"`
	// ArchiveAfterSend files the message being replied to once the reply is on
	// its way. It is what the Send and archive button asks for, and it is a
	// property of this send rather than a stored preference: the same reader
	// wants the conversation gone from the list on one reply and kept in front
	// of them on the next.
	ArchiveAfterSend bool `json:"archive_after_send,omitempty"`
	// calendarReply is the iCalendar answer to an invitation, sent beside the
	// text body as its text/calendar alternative. Only the invitation card's
	// route sets it; nothing a browser posts can.
	calendarReply []byte
	// submissionID is the name the browser gave this send (composeSubmissionID),
	// read from the request's header and never from its body. Empty for a send
	// nobody can ask about again.
	submissionID string
}

type composeExistingAttachment struct {
	ID          int64  `json:"id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	DownloadURL string `json:"download_url"`
}

type composeAttachment struct {
	Field       string `json:"field"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	ContentID   string `json:"content_id"`
	Inline      bool   `json:"inline"`
	Size        int64  `json:"size,omitempty"`
	Data        []byte `json:"-"`
}

type syncFolderView struct {
	Mailbox    store.MailboxSummary
	IsRunning  bool
	LastRun    *store.SyncRun
	CanSyncNow bool
}

// New wires the HTTP server dependency graph. It also installs default session
// TTL, sync runner, and SMTP sender so tests can pass only the collaborators they
// care about.
func New(opts Options) (*Server, error) {
	if opts.SessionTTL == 0 {
		opts.SessionTTL = 30 * 24 * time.Hour
	}
	var ownedSyncRunnerCancel context.CancelFunc
	if opts.SyncRunner == nil && opts.Syncer != nil {
		var runnerContext context.Context
		runnerContext, ownedSyncRunnerCancel = context.WithCancel(context.Background())
		opts.SyncRunner = syncer.NewRunnerWithContext(runnerContext, opts.Syncer)
	}
	if strings.TrimSpace(opts.PluginDir) == "" {
		opts.PluginDir = "plugins"
	}
	// Without a usable master key the tokens could not be encrypted, so no
	// manager is built and the Google routes report the server as unconfigured
	// rather than failing at the first click with an internal error.
	if opts.GoogleAuth == nil && opts.Store != nil && len(opts.MasterKey) == 32 {
		opts.GoogleAuth = googleauth.NewManager(
			googleauth.New(opts.Google.ClientID, opts.Google.ClientSecret, opts.Google.RedirectURLs, opts.Google.Scopes),
			opts.Store, opts.MasterKey)
	}
	// The sender is built after the manager so a server that owns both shares
	// one instance; an OAuth account sending through a tokenless sender would
	// fail with nothing to point the user at.
	// Every server has a recorder, including one a test built: the SMTP log is
	// read through the server that owns it, so a shared process-wide tail would
	// let one tenant's attempts appear in another server's answer.
	if opts.SMTPLog == nil {
		opts.SMTPLog = smtplog.NewRecorder()
	}
	if opts.Sender == nil && len(opts.MasterKey) == 32 {
		opts.Sender = &smtpclient.Sender{MasterKey: opts.MasterKey, Tokens: opts.GoogleAuth, Log: opts.SMTPLog}
	}
	if opts.GoogleContacts == nil && opts.GoogleAuth != nil && opts.Store != nil {
		opts.GoogleContacts = googlepeople.NewSyncer(
			opts.Store, opts.Blobs, opts.GoogleAuth, opts.GoogleAuth, googleauth.ScopeContacts)
	}
	if opts.GoogleCalendar == nil && opts.GoogleAuth != nil && opts.Store != nil {
		opts.GoogleCalendar = googlecalendar.NewSyncer(
			opts.Store, opts.GoogleAuth, opts.GoogleAuth, googleauth.ScopeCalendar)
	}
	if opts.MicrosoftAuth == nil && opts.Store != nil && len(opts.MasterKey) == 32 {
		opts.MicrosoftAuth = microsoftauth.NewManager(
			microsoftauth.New(opts.Microsoft.ClientID, opts.Microsoft.ClientSecret, opts.Microsoft.Tenant,
				opts.Microsoft.RedirectURLs, opts.Microsoft.Scopes),
			opts.Store, opts.MasterKey)
	}
	if opts.MicrosoftCalendar == nil && opts.MicrosoftAuth != nil && opts.Store != nil {
		opts.MicrosoftCalendar = m365calendar.NewSyncer(opts.Store, opts.MicrosoftAuth, opts.MicrosoftAuth)
	}
	// Every failure from here on has to release the sync runner's context: it
	// is this function's to own until the Server exists to own it, and a
	// returned error would otherwise leave the runner's goroutine running
	// against a server nobody has a handle to.
	failed := func(err error) (*Server, error) {
		if ownedSyncRunnerCancel != nil {
			ownedSyncRunnerCancel()
		}
		return nil, err
	}
	pluginManifests, err := plugins.LoadManifests(opts.PluginDir)
	if err != nil {
		return failed(err)
	}
	if opts.Store != nil {
		if err := opts.Store.SyncPluginDefinitions(context.Background(), plugins.DefinitionsFromManifests(pluginManifests)); err != nil {
			return failed(err)
		}
	}
	backendPlugins := plugins.NewBackendManager(opts.PluginDir, pluginManifests)
	for _, manifest := range pluginManifests {
		if manifest.Backend == nil || manifest.Backend.Kind != "go-plugin" {
			continue
		}
		if _, _, err := backendPlugins.Plugin(manifest.ID); err != nil {
			log.Printf("backend plugin %s unavailable after load failure: %v", manifest.ID, err)
		}
	}
	events := newEventHub()
	srv := &Server{
		store:                 opts.Store,
		blobs:                 opts.Blobs,
		search:                opts.Search,
		syncer:                opts.Syncer,
		syncRunner:            opts.SyncRunner,
		ownedSyncRunnerCancel: ownedSyncRunnerCancel,
		lifetime:              opts.Lifetime,
		sender:                opts.Sender,
		smtpLog:               opts.SMTPLog,
		masterKey:             opts.MasterKey,
		dataDir:               opts.DataDir,
		databaseTarget:        opts.DatabaseTarget,
		databaseMaxConns:      opts.DatabaseMaxConns,
		indexPath:             opts.IndexPath,
		pluginDir:             opts.PluginDir,
		pluginManifests:       pluginManifests,
		backendPlugins:        backendPlugins,
		protectedAPIRoutes:    newProtectedAPIRouteRegistry(),
		publicAPIRoutes:       newProtectedAPIRouteRegistry(),
		startedBackendPlugins: map[string]plugins.BackendPlugin{},
		sessionTTL:            opts.SessionTTL,
		cookieSecure:          opts.CookieSecure,
		publicURL:             strings.TrimSpace(opts.PublicURL),
		trustedProxies:        opts.TrustedProxies,
		webhookToken:          strings.TrimSpace(opts.WebhookToken),
		googleAuth:            opts.GoogleAuth,
		googleContacts:        opts.GoogleContacts,
		googleCalendar:        opts.GoogleCalendar,
		microsoftAuth:         opts.MicrosoftAuth,
		microsoftCalendar:     opts.MicrosoftCalendar,
		events:                events,

		statusRefreshRunning:      map[int64]bool{},
		statusRefreshBlockedUntil: map[int64]time.Time{},
		deletingIMAPAccounts:      map[int64]map[int64]bool{},
		mailListCache:             newMailListCache(),
		mailCategoryCache:         newMailCategoryChromeCache(),
		mailWarmRunning:           map[int64]bool{},
		attachmentRepairRunning:   map[int64]map[int64]bool{},
		inlineRepairAttempted:     map[int64]map[int64]bool{},
		senderContactIconCache:    map[int64]map[string]senderContactIconCacheEntry{},
		composeIdentityCache:      map[int64]composeIdentityCacheEntry{},
		webPushRunning:            map[int64]bool{},
		webPushDirty:              map[int64]bool{},
		webPushClient:             newWebPushHTTPClient(),
		snoozePushRunning:         map[int64]bool{},
		snoozePushDirty:           map[int64]bool{},
		snoozeSchedulerWake:       make(chan struct{}, 1),
		calendarPushRunning:       map[int64]bool{},
		calendarPushDirty:         map[int64]bool{},
		tripPushRunning:           map[int64]bool{},
		tripPushDirty:             map[int64]bool{},
		calendarReminderWake:      make(chan struct{}, 1),
		calendarReminderDirty:     map[int64]bool{},
		retentionSchedulerWake:    make(chan struct{}, 1),
		startedAt:                 time.Now().UTC(),
		// Login backs off per client IP (not per account -- see loginGateKey), so
		// the burst is a little roomier to absorb a few users' typos behind a
		// shared address before throttling sets in. A password-reset request is
		// far more expensive (it sends mail) and never fails visibly, so it
		// throttles sooner and per (IP, address) to bound mail-bombing one victim.
		loginGate:         newBackoffGate(10, time.Second, 15*time.Minute, time.Hour),
		passwordResetGate: newBackoffGate(3, 30*time.Second, time.Hour, 2*time.Hour),
		// Both are keyed by user: whoever gets this far has a password or a
		// session already.
		secondFactorGate:    newBackoffGate(5, 5*time.Second, 15*time.Minute, time.Hour),
		passwordConfirmGate: newBackoffGate(5, 5*time.Second, 15*time.Minute, time.Hour),
	}
	// A calendar sync that landed is what moves the next reminder: an event
	// entered at Google five minutes from now has to wake the reminder loop
	// rather than wait out its idle hour.
	if opts.GoogleCalendar != nil {
		opts.GoogleCalendar.AfterSync = srv.notifyCalendarChanged
	}
	if opts.MicrosoftCalendar != nil {
		opts.MicrosoftCalendar.AfterSync = srv.notifyCalendarChanged
	}
	if opts.Syncer != nil {
		opts.Syncer.Notify = srv.notifyUserChanged
		opts.Syncer.NotifyProgress = srv.notifySyncProgress
		opts.Syncer.NotifyRestoredState = srv.notifySnoozeStateChanged
		// A sync service handed in without a sender sends through the
		// server's. Filled once here, before any request or plugin runs, so
		// the plugin host methods read these fields and never write them.
		if opts.Syncer.Sender == nil {
			opts.Syncer.Sender = opts.Sender
		}
		if len(opts.Syncer.MasterKey) == 0 {
			opts.Syncer.MasterKey = opts.MasterKey
		}
	}
	if opts.SyncRunner != nil {
		// These sweeps visit every tenant, so a database that breaks between
		// the startup scan and this point still surfaces here, before it has
		// been latched and filtered out. Serving the healthy tenants is worth
		// more than the deferred work these two recover, so corruption is
		// reported and the server comes up; anything else is still fatal.
		for _, recovery := range []struct {
			label string
			run   func() error
		}{
			{"recover pending blob cleanups", opts.SyncRunner.RecoverPendingBlobCleanups},
			{"recover pending Inbox arrivals", opts.SyncRunner.RecoverPendingInboxArrivals},
		} {
			err := recovery.run()
			if err == nil {
				continue
			}
			if ownedSyncRunnerCancel != nil {
				ownedSyncRunnerCancel()
			}
			return nil, fmt.Errorf("%s: %w", recovery.label, err)
		}
	}
	srv.startAutoStartBackendPlugins(context.Background())
	srv.warmAllMailFirstPages(context.Background())
	if !opts.DisableBackgroundWorkers {
		srv.resumeNewMailWebPushAsync()
		srv.resumeSnoozeReminderWebPushAsync()
		srv.resumeCalendarReminderWebPushAsync()
		srv.resumeTripWebPushAsync()
		srv.startSnoozeScheduler()
		srv.startCalendarReminderScheduler()
		srv.startRetentionScheduler()
	}
	return srv, nil
}

// Handler defines the browser/API/static route surface, then wraps it with session
// lookup and security headers. SPA routes intentionally point at handleApp so a
// hard reload keeps the client-side URL.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleHome)
	// Registered as its own exact pattern so ServeMux routes it here, ahead of
	// the "/api/" subtree that requires a session: the probe must answer
	// without authentication.
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/", s.handleAPI)
	mux.HandleFunc("/assets/", s.handleFrontendAsset)
	for _, manifest := range webManifestPaths {
		mux.HandleFunc(manifest, s.handleWebManifest)
	}
	mux.HandleFunc("/sw.js", s.handleFrontendAsset)
	mux.HandleFunc("/offline.html", s.handleFrontendAsset)
	mux.HandleFunc("/icon.svg", s.handleFrontendAsset)
	mux.HandleFunc("/icons/", s.handleFrontendAsset)
	mux.HandleFunc("/android/latest.json", s.handleAndroidLatest)
	mux.HandleFunc("/android/rolltop.apk", s.handleAndroidAPK)
	mux.HandleFunc("/android/", s.handleFrontendAsset)
	// Every client-side route comes from the one declaration in spa.go, so a
	// page cannot be served without also being recognized by isAppRoute.
	for _, route := range spaRoutes {
		if route.exact {
			mux.HandleFunc(route.path, s.handleApp)
		}
		if route.prefix && !route.ownPrefixHandler {
			mux.HandleFunc(route.path+"/", s.handleApp)
		}
	}
	mux.HandleFunc("/contacts/", s.handleContactOrApp)
	mux.HandleFunc("/webhooks/sync", s.handleSyncWebhook)
	mux.HandleFunc(attachmentRoutePrefix, s.handleAttachment)
	mux.HandleFunc(attachmentArchiveRoutePrefix, s.handleAttachmentArchive)
	mux.HandleFunc("/blobs/", s.handleBlob)
	mux.HandleFunc(remoteimages.CachedURLPrefix, s.handleRemoteImage)
	mux.HandleFunc("/brand-icons/", s.handleBrandIcon)
	mux.HandleFunc("/plugins/", s.handlePluginRoute)
	return s.securityHeaders(s.withCurrentUser(s.limitRequestBody(mux)))
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		// frame-ancestors 'none' (with the legacy X-Frame-Options below for old
		// browsers) forbids embedding the app in any frame, which is what stops a
		// clickjacking page from overlaying it.
		// script-src is 'self' plus 'wasm-unsafe-eval' (openpgp/pdfium compile
		// WebAssembly) and no 'unsafe-inline': the shell loads one external module
		// bundle, and the only inline <script> the server emits is the startup
		// bootstrap, which is type="application/json" and never executes. Dropping
		// the module-preload polyfill (vite.config.ts) removed the last executable
		// inline script, so an injected inline <script> can no longer run.
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; script-src 'self' 'wasm-unsafe-eval'; worker-src 'self' blob:; child-src 'self' blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com data:; img-src 'self' data: blob: http: https: cid:; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Frame-Options", "DENY")
		// HSTS only over a secure connection: sending it over plain HTTP is
		// ignored by browsers, and a local http:// deployment must not pin itself
		// to HTTPS it cannot serve. Behind a TLS-terminating proxy the scheme
		// arrives in X-Forwarded-Proto.
		if requestIsHTTPS(r) {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
		}
		w.Header().Set("Link", `<https://rolltop.app>; rel="home"`)
		next.ServeHTTP(w, r)
	})
}

// withCurrentUser resolves the signed session cookie into currentUser context.
// Normal browser/API routes derive user_id only here, never from request params.
func (s *Server) withCurrentUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(sessionCookie)
		if err == nil && cookie.Value != "" {
			hash := mmcrypto.TokenHash(cookie.Value)
			sess, user, err := s.store.GetSessionUser(r.Context(), hash)
			switch {
			case err == nil:
				cu := currentUser{User: user, SessionHash: sess.TokenHash, SessionToken: cookie.Value, SignedInAt: sess.CreatedAt}
				r = r.WithContext(context.WithValue(r.Context(), userContextKey, cu))
			case store.IsNotFound(err):
				// Missing or expired session row: genuinely signed out.
			case clientAbandonedRequest(r.Context()):
				// Stay anonymous without logging so ordinary tab closes do not
				// read like store failures.
			default:
				// A store failure (busy database under heavy sync, disk
				// pressure) must not demote a valid session to anonymous:
				// that turns every route into 401 "login required" and forces
				// a spurious logout. Record it so session-dependent routes
				// answer 503 while assets, login, and logout still work.
				log.Printf("session lookup failed: %v", err)
				r = r.WithContext(context.WithValue(r.Context(), sessionErrorContextKey, err))
			}
		}
		next.ServeHTTP(w, r)
	})
}

// clientAbandonedRequest reports whether the browser gave up on this request.
//
// The request context is the only trustworthy signal. Classifying by the error
// the store returned would be wrong: a deadline the store or SQLite driver
// applies internally under lock contention also surfaces as
// context.DeadlineExceeded while the browser is still waiting for an answer,
// and treating that as an abandoned request demotes a valid session to
// anonymous, which is the spurious logout the caller's default branch exists
// to prevent.
func clientAbandonedRequest(ctx context.Context) bool {
	return ctx.Err() != nil
}

func current(r *http.Request) (currentUser, bool) {
	cu, ok := r.Context().Value(userContextKey).(currentUser)
	return cu, ok
}

// sessionLookupFailed reports whether this request carried a session cookie
// that could not be resolved because of a store failure (as opposed to a
// missing or expired session).
func sessionLookupFailed(r *http.Request) bool {
	_, failed := r.Context().Value(sessionErrorContextKey).(error)
	return failed
}

func sessionUnavailable(w http.ResponseWriter) {
	http.Error(w, "session lookup temporarily unavailable, retry shortly", http.StatusServiceUnavailable)
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if _, ok := s.requireAuth(w, r); !ok {
		return
	}
	http.Redirect(w, r, defaultMailPath, http.StatusSeeOther)
}

// handleHealth is an unauthenticated liveness probe for container
// orchestration (the compose healthcheck, load balancers, uptime monitors). It
// reports only that the process is up and serving HTTP; it deliberately does
// not touch the database. The app already blocks on the database at startup, so
// a probe that failed on a transient database blip would only get the
// orchestrator to restart a process that is otherwise working correctly.
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, "ok\n")
	}
}

func (s *Server) handleSyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if s.webhookToken == "" || !s.validWebhookToken(r) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if s.syncRunner == nil {
		http.Error(w, "sync is not configured", http.StatusServiceUnavailable)
		return
	}
	userIDs, err := s.store.ListUserIDsWithAccounts(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	type result struct {
		UserID  int64  `json:"user_id"`
		Started bool   `json:"started"`
		Folder  string `json:"folder"`
	}
	resp := struct {
		Results []result `json:"results"`
	}{Results: make([]result, 0, len(userIDs))}
	// Bounded by the request, not only per user. Admission waits for one
	// tenant's barrier under its own budget; walking the whole installation
	// serially would otherwise pay that budget again for every stuck tenant,
	// long after whoever called this webhook stopped listening. When the
	// request ends, the users still in the list are reported unstarted rather
	// than kept waiting for nobody.
	for _, userID := range userIDs {
		started := s.syncRunner.StartMailboxesWithinContext(r.Context(), userID, []string{"INBOX"})
		resp.Results = append(resp.Results, result{UserID: userID, Started: started, Folder: "INBOX"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) validWebhookToken(r *http.Request) bool {
	// Header only: a token in the URL query lands in access logs, proxy logs,
	// and Referer headers, so accepting it there leaks the credential.
	got := strings.TrimSpace(r.Header.Get("X-Rolltop-Webhook-Token"))
	if got == "" {
		if authz := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(strings.ToLower(authz), "bearer ") {
			got = strings.TrimSpace(authz[len("bearer "):])
		}
	}
	if got == "" || s.webhookToken == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.webhookToken)) == 1
}

// handleAttachment serves a tenant-scoped attachment. If no standalone attachment
// blob exists, it falls back to the parent raw message blob or IMAP hydration and
// extracts the matching MIME part just in time.
func (s *Server) handleAttachment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	pathValue := r.URL.Path
	inline := false
	switch {
	case strings.HasSuffix(pathValue, "/download"):
		pathValue = strings.TrimSuffix(pathValue, "/download")
	case strings.HasSuffix(pathValue, "/inline"):
		pathValue = strings.TrimSuffix(pathValue, "/inline")
		inline = true
	}
	id, ok := idFromPath(pathValue, attachmentRoutePrefix)
	if !ok {
		http.NotFound(w, r)
		return
	}
	att, err := s.store.GetAttachmentForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		attachmentUnavailable(w, cu.User.ID, id, "no attachment row for this user")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if strings.TrimSpace(att.BlobPath) != "" && s.blobs != nil {
		file, err := s.blobs.OpenUserBlob(cu.User.ID, att.BlobPath)
		if err == nil {
			defer file.Close()
			setMailResourceHeaders(w, att.ContentType)
			w.Header().Set("Content-Disposition", attachmentContentDisposition(inline, att.Filename, att.ContentType))
			_, _ = io.Copy(w, file)
			return
		}
		// A stored blob file that will not open is not the end of the request.
		// The part is also in the raw message, which the branch below extracts
		// it from - the same route every attachment saved without its own blob
		// already takes - and answering a picture the message still carries
		// with a 404 would leave the reader with a broken image for a file
		// retention pruned or a copy that never reached disk.
		log.Printf("attachment blob unavailable, falling back to the raw message user_id=%d attachment_id=%d path=%q: %v", cu.User.ID, att.ID, att.BlobPath, err)
	}

	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, att.MessageID)
	if store.IsNotFound(err) {
		attachmentUnavailable(w, cu.User.ID, att.ID, "message row is gone")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	raw, err := s.rawMessageBytes(r.Context(), cu.User.ID, msg)
	if err != nil {
		http.Error(w, "attachment body is not available locally and could not be fetched from IMAP", http.StatusGone)
		return
	}
	parsed, err := mailparse.Parse(raw)
	if err != nil {
		http.Error(w, "attachment body could not be parsed from the message", http.StatusGone)
		return
	}
	file, ok := matchingAttachment(att, parsed.Files)
	if !ok {
		attachmentUnavailable(w, cu.User.ID, att.ID, fmt.Sprintf("no matching part in the raw message (content_id=%q filename=%q content_type=%q parts=%d)", att.ContentID, att.Filename, att.ContentType, len(parsed.Files)))
		return
	}
	contentType := file.ContentType
	if strings.TrimSpace(contentType) == "" {
		contentType = att.ContentType
	}
	setMailResourceHeaders(w, contentType)
	w.Header().Set("Content-Disposition", attachmentContentDisposition(inline, att.Filename, contentType))
	_, _ = w.Write(file.Data)
}

// attachmentUnavailable answers the 404 and records which of the handler's
// several dead ends produced it. The reader sees the same broken image for all
// of them, and the console line it logs names only the URL, so without this the
// difference between a row that is gone, a message that is gone and a part that
// no longer parses out of the message is not recoverable after the fact.
func attachmentUnavailable(w http.ResponseWriter, userID, attachmentID int64, reason string) {
	log.Printf("attachment unavailable user_id=%d attachment_id=%d reason=%s", userID, attachmentID, reason)
	http.Error(w, "attachment not found", http.StatusNotFound)
}

func attachmentContentDisposition(inline bool, filename, contentType string) string {
	disposition := "attachment"
	if inline && strings.HasPrefix(mailResourceContentType(contentType), "image/") {
		disposition = "inline"
	}
	name := path.Base(strings.TrimSpace(filename))
	if name == "." || name == "/" || name == "" {
		name = "attachment"
	}
	return fmt.Sprintf("%s; filename=%q", disposition, name)
}

// handleBlob serves a raw blob record for the signed-in user. Message blobs can be
// regenerated from IMAP/local hydration when retention has pruned the file but the
// metadata still points at a fetchable message.
func (s *Server) handleBlob(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Vary", "Cookie")
	id, ok := idFromPath(r.URL.Path, "/blobs/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	blobRec, err := s.store.GetBlobForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	file, err := s.blobs.OpenUserBlob(cu.User.ID, blobRec.Path)
	if err != nil {
		if blobRec.Kind != "message" && blobRec.Kind != "message-remote" {
			http.NotFound(w, r)
			return
		}
		msg, err := s.store.GetMessageByBlobIDForUser(r.Context(), cu.User.ID, blobRec.ID)
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		raw, err := s.rawMessageBytes(r.Context(), cu.User.ID, msg)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		setMailResourceHeaders(w, "message/rfc822")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(blobRec.Path)))
		_, _ = w.Write(raw)
		return
	}
	defer file.Close()
	if blobRec.Kind == "message" {
		setMailResourceHeaders(w, "message/rfc822")
	} else {
		setMailResourceHeaders(w, "application/octet-stream")
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(blobRec.Path)))
	_, _ = io.Copy(w, file)
}

// matchingAttachment reconciles stored attachment metadata with freshly parsed MIME
// parts. Content-ID wins for inline media, then filename/size, then type/size.
func matchingAttachment(target store.Attachment, files []mailparse.Attachment) (mailparse.Attachment, bool) {
	i := matchingAttachmentIndex(target, files)
	if i < 0 {
		return mailparse.Attachment{}, false
	}
	return files[i], true
}

// matchingAttachmentIndex is matchingAttachment answering with the position of
// the part, so a caller resolving several rows against one parse can take each
// part only once.
func matchingAttachmentIndex(target store.Attachment, files []mailparse.Attachment) int {
	targetName := strings.TrimSpace(target.Filename)
	targetCID := strings.Trim(target.ContentID, "<>")
	targetType := strings.TrimSpace(strings.ToLower(target.ContentType))
	for i, file := range files {
		if targetCID != "" && strings.EqualFold(strings.Trim(file.ContentID, "<>"), targetCID) {
			return i
		}
	}
	for i, file := range files {
		if targetName != "" && strings.EqualFold(strings.TrimSpace(file.Filename), targetName) {
			if target.Size <= 0 || int64(len(file.Data)) == target.Size {
				return i
			}
		}
	}
	for i, file := range files {
		if targetName != "" && strings.EqualFold(strings.TrimSpace(file.Filename), targetName) {
			return i
		}
		if targetType != "" && strings.EqualFold(strings.TrimSpace(file.ContentType), targetType) && target.Size > 0 && int64(len(file.Data)) == target.Size {
			return i
		}
	}
	return -1
}

// loadMailboxChrome assembles the shared folder/sync state used by API presenters
// and the React chrome. It may kick off a cheap background STATUS refresh when remote
// counters are stale.
func (s *Server) loadMailboxChrome(ctx context.Context, userID int64, data *viewData) {
	if data == nil {
		return
	}
	if boxes, err := s.store.ListMailboxesForUser(ctx, userID); err == nil {
		boxes = s.filterDeletingMailboxes(userID, boxes)
		data.Mailboxes = boxes
		s.maybeRefreshMailboxStatuses(userID, boxes)
	}
	if runs, err := s.store.ListSyncRunsForUser(ctx, userID, 50); err == nil && len(runs) > 0 {
		latest := runs[0]
		data.LatestSyncRun = &latest
		for _, run := range runs {
			if strings.EqualFold(strings.TrimSpace(run.Status), "running") {
				data.ActiveSyncRuns = append(data.ActiveSyncRuns, run)
			}
		}
	}
	// Looked up on its own rather than picked out of the bounded feed above: a
	// busy account produces more than that feed holds within the day this notice
	// covers, and the run would silently drop out of it.
	if run, err := s.store.LatestSyncRunWithMarkerForUser(ctx, userID, syncer.MoveSyncRunMarker); err == nil {
		data.UnfinishedMoveRun = unfinishedMoveRun(run)
	}
	if s.syncRunner != nil {
		data.SyncRunning = s.syncRunner.IsRunning(userID)
	}
}

// unfinishedMoveRunMaxAge bounds how long a move that left messages behind keeps
// reporting itself. The messages really are still there, but an indefinite notice
// for a delete the user has long since dealt with is just noise.
const unfinishedMoveRunMaxAge = 24 * time.Hour

// unfinishedMoveRun decides whether the newest move is worth telling the user
// about. A move still running reports itself through the ordinary progress
// display, and a newest move that succeeded means nothing is outstanding.
func unfinishedMoveRun(run store.SyncRun) *store.SyncRun {
	status := strings.ToLower(strings.TrimSpace(run.Status))
	if status == "running" || status == "ok" {
		return nil
	}
	if strings.TrimSpace(run.Error) == "" || time.Since(run.UpdatedAt) > unfinishedMoveRunMaxAge {
		return nil
	}
	return &run
}

func (s *Server) maybeRefreshMailboxStatuses(userID int64, boxes []store.MailboxSummary) {
	if s.syncer == nil || s.syncer.Fetcher == nil || len(boxes) == 0 {
		return
	}
	cutoff := time.Now().Add(-mailboxStatusRefreshInterval)
	needsRefresh := false
	for _, box := range boxes {
		if box.StatusCheckedAt.IsZero() || box.StatusCheckedAt.Before(cutoff) {
			needsRefresh = true
			break
		}
	}
	if !needsRefresh {
		return
	}
	s.refreshMailboxStatusesAsync(userID)
}

// refreshMailboxStatusesAsync deduplicates and rate-limits background STATUS
// refreshes so opening settings or the sidebar does not start overlapping IMAP
// probes for the same user.
func (s *Server) refreshMailboxStatusesAsync(userID int64) {
	if s.syncer == nil || s.syncer.Fetcher == nil {
		return
	}
	if s.syncRunner != nil && s.syncRunner.IsRunning(userID) {
		return
	}
	now := time.Now()
	s.statusMu.Lock()
	if s.statusRefreshRunning[userID] {
		s.statusMu.Unlock()
		return
	}
	if until, ok := s.statusRefreshBlockedUntil[userID]; ok && now.Before(until) {
		s.statusMu.Unlock()
		return
	}
	s.statusRefreshRunning[userID] = true
	s.statusMu.Unlock()

	go func() {
		defer func() {
			s.statusMu.Lock()
			delete(s.statusRefreshRunning, userID)
			s.statusMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if _, err := s.syncer.DiscoverMailboxes(ctx, userID); err != nil {
			log.Printf("refresh mailbox statuses user_id=%d: %v", userID, err)
			s.statusMu.Lock()
			s.statusRefreshBlockedUntil[userID] = time.Now().Add(mailboxStatusRefreshFailureBackoff)
			s.statusMu.Unlock()
			return
		}
		s.statusMu.Lock()
		delete(s.statusRefreshBlockedUntil, userID)
		s.statusMu.Unlock()
	}()
}

// syncFolderViews joins mailbox summaries with complete per-folder sync history
// and search index counts for the settings folder-sync UI.
func (s *Server) syncFolderViews(ctx context.Context, userID int64) ([]syncFolderView, error) {
	return s.buildSyncFolderViews(ctx, userID, true, true)
}

// syncFolderProgressViews skips static effective-mode resolution and historical
// sync-run ranking because the polling DTO contains only changing counters and
// current runner state. The full account response still supplies both.
func (s *Server) syncFolderProgressViews(ctx context.Context, userID int64) ([]syncFolderView, error) {
	return s.buildSyncFolderViews(ctx, userID, false, false)
}

func (s *Server) buildSyncFolderViews(ctx context.Context, userID int64, includeCanSyncNow, includeLastRuns bool) ([]syncFolderView, error) {
	boxes, err := s.store.ListMailboxesForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	boxes = s.filterDeletingMailboxes(userID, boxes)
	var runs []store.SyncRun
	if includeLastRuns {
		runs, err = s.store.ListLatestSyncRunsByMailboxForUser(ctx, userID)
		if err != nil {
			return nil, err
		}
	}
	var searchCounts map[int64]int
	if s.search != nil {
		searchCounts = map[int64]int{}
		needsSearchCounts := false
		for _, box := range boxes {
			if box.IncludeInSearch && box.SearchIndexKnown {
				needsSearchCounts = true
				break
			}
		}
		if needsSearchCounts {
			searchCounts, err = s.store.CountSearchIndexedMessagesByMailbox(ctx, userID)
			if err != nil {
				return nil, err
			}
		}
	}
	lastByFolder := map[string]store.SyncRun{}
	for _, run := range runs {
		name := strings.ToLower(strings.TrimSpace(run.CurrentMailbox))
		if name == "" {
			continue
		}
		key := fmt.Sprintf("%d:%s", run.AccountID, name)
		if _, ok := lastByFolder[key]; !ok {
			lastByFolder[key] = run
		}
	}
	out := make([]syncFolderView, 0, len(boxes))
	for _, box := range boxes {
		if searchCounts != nil {
			setMailboxSearchIndexStats(&box, searchCounts[box.ID], box.SearchIndexPurged)
		}
		canSyncNow := false
		if includeCanSyncNow {
			effectiveMode := box.SyncMode
			if effectiveMode == "inherit" {
				if mode, err := s.store.EffectiveMailboxSyncMode(ctx, userID, box.AccountID, box.Mailbox); err == nil {
					effectiveMode = mode
				}
			}
			canSyncNow = effectiveMode != "never"
		}
		view := syncFolderView{
			Mailbox:    box,
			CanSyncNow: canSyncNow,
		}
		if s.syncRunner != nil {
			view.IsRunning = s.syncRunner.IsAccountMailboxRunning(userID, box.AccountID, box.Name)
		}
		if run, ok := lastByFolder[fmt.Sprintf("%d:%s", box.AccountID, strings.ToLower(strings.TrimSpace(box.Name)))]; ok {
			r := run
			view.LastRun = &r
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Server) markDeletingIMAPAccount(userID, accountID int64) {
	s.deletingMu.Lock()
	defer s.deletingMu.Unlock()
	if s.deletingIMAPAccounts[userID] == nil {
		s.deletingIMAPAccounts[userID] = map[int64]bool{}
	}
	s.deletingIMAPAccounts[userID][accountID] = true
}

func (s *Server) clearDeletingIMAPAccount(userID, accountID int64) {
	s.deletingMu.Lock()
	defer s.deletingMu.Unlock()
	if s.deletingIMAPAccounts[userID] == nil {
		return
	}
	delete(s.deletingIMAPAccounts[userID], accountID)
	if len(s.deletingIMAPAccounts[userID]) == 0 {
		delete(s.deletingIMAPAccounts, userID)
	}
}

func (s *Server) imapAccountDeleting(userID, accountID int64) bool {
	s.deletingMu.Lock()
	defer s.deletingMu.Unlock()
	return s.deletingIMAPAccounts[userID] != nil && s.deletingIMAPAccounts[userID][accountID]
}

func (s *Server) filterDeletingAccounts(userID int64, accounts []store.MailAccount) []store.MailAccount {
	if len(accounts) == 0 {
		return accounts
	}
	out := accounts[:0]
	for _, account := range accounts {
		if !s.imapAccountDeleting(userID, account.ID) {
			out = append(out, account)
		}
	}
	return out
}

func (s *Server) filterDeletingMailboxes(userID int64, boxes []store.MailboxSummary) []store.MailboxSummary {
	if len(boxes) == 0 {
		return boxes
	}
	out := boxes[:0]
	for _, box := range boxes {
		if !s.imapAccountDeleting(userID, box.AccountID) {
			out = append(out, box)
		}
	}
	return out
}

func setMailboxSearchIndexStats(box *store.MailboxSummary, indexed int, purged bool) {
	if box == nil || !box.IncludeInSearch {
		return
	}
	if !box.SearchIndexKnown {
		return
	}
	// The marker is written only after a successful Bleve commit. Exact missing
	// and stale-document reconciliation remains in background index repair; this
	// settings counter deliberately avoids opening or enumerating the index.
	total := box.LocalMessageCount
	percent := boundedPercent(indexed, total)
	box.SearchIndexedCount = &indexed
	box.SearchIndexTotal = &total
	box.SearchIndexPercent = &percent
	box.SearchIndexPurged = purged
}

func boundedPercent(done, total int) int {
	if total <= 0 {
		return 0
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	return (done * 100) / total
}

// requestIsHTTPS reports whether the browser reached the server over TLS,
// either directly or through a proxy that terminated it and forwarded the
// original scheme.
// requestIsHTTPS defers to the shared plugin helper so the core cookie/HSTS
// logic and the plugins agree on when a request counts as HTTPS -- including a
// forwarded-proto value with surrounding whitespace or a proxy chain, which a
// bare EqualFold on the raw header would misread as plain HTTP.
func requestIsHTTPS(r *http.Request) bool {
	return plugins.RequestIsHTTPS(r)
}

// cookieSecureFor decides whether to mark a cookie Secure. An explicit
// ROLLTOP_COOKIE_SECURE forces it on regardless of the request; otherwise it
// tracks the request scheme, so an HTTPS deployment gets Secure cookies with no
// configuration while a plain-HTTP local run still works (a browser silently
// drops a Secure cookie sent over http://).
func (s *Server) cookieSecureFor(r *http.Request) bool {
	return s.cookieSecure || requestIsHTTPS(r)
}

// issueSession opens a session. Only loginUser and the second step of a sign-in
// may call it; see loginUser. Without a second factor passed it answers
// store.ErrTwoFactorChanged for a user who has one.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, userID int64, secondFactorPassed bool) error {
	token, err := auth.NewOpaqueToken()
	if err != nil {
		return err
	}
	expires := time.Now().UTC().Add(s.sessionTTL)
	if secondFactorPassed {
		_, err = s.store.CreateSession(r.Context(), userID, mmcrypto.TokenHash(token), expires)
	} else {
		err = s.store.CreateSessionWithoutSecondFactor(r.Context(), userID, mmcrypto.TokenHash(token), expires)
	}
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.cookieSecureFor(r),
	})
	s.clearCookie(w, r, csrfCookie)
	// A sign-in somebody gave up at the code step is over once anybody is in.
	s.clearCookie(w, r, loginChallengeCookie)
	return nil
}

// requireResourceAuth resolves the user for asset routes that hide their
// existence from anonymous callers by answering 404. A session the store could
// not check answers 503 instead: a 404 there reads to the browser as "this
// icon does not exist" and gets cached for the rest of the session, long after
// the store recovered.
func (s *Server) requireResourceAuth(w http.ResponseWriter, r *http.Request) (currentUser, bool) {
	if cu, ok := current(r); ok {
		return cu, true
	}
	if sessionLookupFailed(r) {
		sessionUnavailable(w)
		return currentUser{}, false
	}
	http.NotFound(w, r)
	return currentUser{}, false
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (currentUser, bool) {
	// A resolved session already proves users exist; skip the CountUsers
	// round-trip that would otherwise run on every authenticated request.
	if cu, ok := current(r); ok {
		return cu, true
	}
	if sessionLookupFailed(r) {
		// The session cookie could not be checked against the store; a
		// redirect to /login here would force a spurious logout.
		sessionUnavailable(w)
		return currentUser{}, false
	}
	usersExist, err := s.usersExist(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return currentUser{}, false
	}
	if !usersExist {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return currentUser{}, false
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
	return currentUser{}, false
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (currentUser, bool) {
	cu, ok := s.requireAuth(w, r)
	if !ok {
		return currentUser{}, false
	}
	if !cu.User.IsAdmin {
		http.Error(w, "forbidden", http.StatusForbidden)
		return currentUser{}, false
	}
	return cu, true
}

// usersExist reports whether at least one local user account exists. Callers
// must treat an error as "unknown", never as "no users": claiming no users on
// a transient store failure sends signed-in browsers back to the first-run
// admin setup screen and would let /api/setup mint a fresh admin account.
func (s *Server) usersExist(ctx context.Context) (bool, error) {
	n, err := s.store.CountUsers(ctx)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Server) csrfToken(w http.ResponseWriter, r *http.Request) string {
	if cookie, err := r.Cookie(sessionCookie); err == nil && cookie.Value != "" {
		return s.csrfForBase(cookie.Value)
	}
	cookie, err := r.Cookie(csrfCookie)
	base := ""
	if err == nil {
		base = cookie.Value
	}
	if base == "" {
		base, _ = auth.NewOpaqueToken()
		http.SetCookie(w, &http.Cookie{
			Name:     csrfCookie,
			Value:    base,
			Path:     "/",
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   s.cookieSecureFor(r),
		})
	}
	return s.csrfForBase(base)
}

func (s *Server) verifyCSRF(w http.ResponseWriter, r *http.Request) bool {
	base := ""
	if cookie, err := r.Cookie(sessionCookie); err == nil {
		base = cookie.Value
	} else if cookie, err := r.Cookie(csrfCookie); err == nil {
		base = cookie.Value
	}
	if base == "" {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return false
	}
	expected := s.csrfForBase(base)
	// The header is read first because reading the form field parses the whole
	// body, before the route behind this check has said how much it accepts.
	got := r.Header.Get("X-CSRF-Token")
	if got == "" {
		got = r.FormValue("csrf_token")
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) != 1 {
		http.Error(w, "bad csrf token", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) csrfForBase(base string) string {
	mac := hmac.New(sha256.New, s.masterKey)
	mac.Write([]byte("rolltop-csrf\x00"))
	mac.Write([]byte(base))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// serverError answers a handler failure and records its cause. Every internal
// failure funnels through here, so this is the one place that decides what the
// operator gets to see.
func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	if isClientDisconnect(err) {
		http.Error(w, "request canceled", http.StatusRequestTimeout)
		return
	}
	logHandlerError(r, err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

// apiError answers with a JSON API error and records the cause behind it. A
// handler that maps a backend failure onto a status must use this rather than
// writeAPIError, which knows only the message the client sees.
func (s *Server) apiError(w http.ResponseWriter, r *http.Request, status int, message string, err error) {
	logHandlerError(r, err)
	writeAPIError(w, status, message)
}

// isClientDisconnect reports whether err is the ordinary result of a client
// abandoning a request rather than a server-side failure. withCurrentUser
// classifies session lookups the same way: a closed tab must not read like a
// store failure in the operator log.
func isClientDisconnect(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// logHandlerError records a handler failure together with the request that
// produced it, so a single line names both the fault and the endpoint. Only the
// path is logged: query strings carry search terms, which are mail content.
func logHandlerError(r *http.Request, err error) {
	if err == nil || isClientDisconnect(err) {
		return
	}
	if r == nil {
		logging.Errorf("server error: %v", err)
		return
	}
	logging.Errorf("server error %s %s: %v", r.Method, r.URL.Path, err)
}

func methodNotAllowed(w http.ResponseWriter) {
	w.Header().Set("Allow", "GET, POST")
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
}

func idFromPath(value, prefix string) (int64, bool) {
	if !strings.HasPrefix(value, prefix) {
		return 0, false
	}
	rest := strings.Trim(strings.TrimPrefix(value, prefix), "/")
	if rest == "" || strings.Contains(rest, "/") {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func atoiDefault(value string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func pageFromRequest(r *http.Request) int {
	page := atoiDefault(r.URL.Query().Get("page"), 1)
	if page < 1 {
		return 1
	}
	return page
}

// defaultMailPath is the list a signed-in reader lands on. It matches the
// frontend's own default so a server redirect and an in-app navigation open the
// same list; Relevant is the mail left once the machine-generated traffic has
// been named, and All Mail stays one click away in the sidebar.
const defaultMailPath = "/mail/relevant"
