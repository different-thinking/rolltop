// File overview: Account, SMTP server, identity, folder settings, and setup API handlers.

package web

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/netguard"
	"rolltop/backend/search"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

type accountSettingsInput struct {
	ID                  int64  `json:"id"`
	Email               string `json:"email"`
	Label               string `json:"label"`
	Host                string `json:"host"`
	Port                int    `json:"port"`
	Username            string `json:"username"`
	Password            string `json:"password"`
	UseTLS              bool   `json:"use_tls"`
	SMTPHost            string `json:"smtp_host"`
	SMTPPort            int    `json:"smtp_port"`
	SMTPUsername        string `json:"smtp_username"`
	SMTPPassword        string `json:"smtp_password"`
	SMTPUseTLS          bool   `json:"smtp_use_tls"`
	SMTPSameAsIMAP      bool   `json:"smtp_same_as_imap"`
	Mailbox             string `json:"mailbox"`
	SyncIntervalMinutes int    `json:"sync_interval_minutes"`
	AuthType            string `json:"auth_type"`
	GoogleConnectionID  int64  `json:"google_connection_id"`
	SyncStartAt         string `json:"sync_start_at"`
}

const slowSettingsRequestThreshold = 500 * time.Millisecond

type settingsRequestStage struct {
	name     string
	duration time.Duration
}

type settingsRequestTimer struct {
	started time.Time
	last    time.Time
	stages  []settingsRequestStage
}

func newSettingsRequestTimer() *settingsRequestTimer {
	now := time.Now()
	return &settingsRequestTimer{started: now, last: now}
}

func (t *settingsRequestTimer) mark(name string) {
	now := time.Now()
	t.stages = append(t.stages, settingsRequestStage{name: name, duration: now.Sub(t.last)})
	t.last = now
}

func (t *settingsRequestTimer) writeServerTiming(w http.ResponseWriter) {
	parts := make([]string, 0, len(t.stages))
	for _, stage := range t.stages {
		milliseconds := float64(stage.duration) / float64(time.Millisecond)
		parts = append(parts, stage.name+";dur="+strconv.FormatFloat(milliseconds, 'f', 1, 64))
	}
	if len(parts) > 0 {
		w.Header().Set("Server-Timing", strings.Join(parts, ", "))
	}
}

func (t *settingsRequestTimer) logIfSlow(endpoint string, userID int64) {
	total := time.Since(t.started)
	if total < slowSettingsRequestThreshold {
		return
	}
	parts := make([]string, 0, len(t.stages))
	for _, stage := range t.stages {
		parts = append(parts, stage.name+"="+stage.duration.Round(time.Millisecond).String())
	}
	log.Printf("slow settings request endpoint=%s user_id=%d total=%s stages=%s",
		endpoint, userID, total.Round(time.Millisecond), strings.Join(parts, ","))
}

// apiAccount is the settings dashboard endpoint. It returns the account graph
// needed by the React settings page; writes happen through the IMAP/SMTP/identity
// endpoints so account-server editing stays explicit.
func (s *Server) apiAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	timer := newSettingsRequestTimer()
	defer timer.logIfSlow("account", cu.User.ID)
	accounts, err := s.store.ListMailAccountsForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("imap-accounts")
	accounts = s.filterDeletingAccounts(cu.User.ID, accounts)
	refreshMailboxStatuses := len(accounts) > 0 && s.syncer != nil && s.syncer.Fetcher != nil
	smtpAccounts, err := s.store.ListSMTPAccountsForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("smtp-accounts")
	identities, err := s.store.ListCachedMailIdentitiesForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("identities")
	meContacts, err := s.store.ListMeContactsForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("me-contacts")
	runs, err := s.store.ListSyncRunsForUser(r.Context(), cu.User.ID, 20)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("recent-runs")
	needsPassword, notice := s.accountCredentialNotice(r.Context(), cu.User.ID)
	timer.mark("credential-notice")
	folders, err := s.syncFolderViews(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("folders")
	timer.writeServerTiming(w)
	writeJSONCached(w, r, map[string]any{
		"imap_accounts":          s.apiAccountsWithGoogleIdentity(r.Context(), cu.User.ID, accounts),
		"smtp_accounts":          apiSMTPAccountsFromStore(smtpAccounts),
		"identities":             apiMailIdentitiesFromStore(identities),
		"me_contacts":            apiContactsFromStore(meContacts),
		"sync_runs":              apiSyncRuns(runs),
		"sync_folders":           apiSyncFolders(folders),
		"notice":                 notice,
		"account_needs_password": needsPassword,
	})
	if refreshMailboxStatuses {
		s.refreshMailboxStatusesAsync(cu.User.ID)
	}
}

// apiAccountFolderProgress returns only the counters that can change during a
// sync or index rebuild. It is intentionally local-only: polling settings must
// never start an IMAP request or reload the full account/credential graph.
func (s *Server) apiAccountFolderProgress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	timer := newSettingsRequestTimer()
	defer timer.logIfSlow("folder-progress", cu.User.ID)
	folders, err := s.syncFolderProgressViews(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	timer.mark("folders")
	timer.writeServerTiming(w)
	writeJSONCached(w, r, map[string]any{
		"folders": apiFolderProgressFromViews(folders),
	})
}

// apiIMAPAccount saves one explicit IMAP server page. It validates ownership via
// user-scoped store lookups and then runs onboarding so SMTP/identity records exist.
func (s *Server) apiIMAPAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in accountSettingsInput
	if !decodeJSON(w, r, &in) {
		return
	}
	account, msg, err := s.saveMailAccountFromInput(r.Context(), cu.User.ID, in)
	if err != nil {
		if msg != "" {
			writeAPIError(w, http.StatusBadRequest, msg)
			return
		}
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		writeAPIError(w, http.StatusBadRequest, "Could not save IMAP account.")
		return
	}
	if err := s.ensureMailAccountOnboarding(r.Context(), cu.User, account, in.ID == 0); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.clearComposeIdentityCache(cu.User.ID)
	// Its folders may have failed over exactly what was just corrected.
	s.syncer.RetryMailboxesNow(cu.User.ID, account.ID)
	writeJSON(w, map[string]any{"ok": true, "account": apiAccountFromStore(account)})
}

func (s *Server) apiIMAPAccountPath(w http.ResponseWriter, r *http.Request, path string) {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	accountID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || accountID <= 0 {
		http.NotFound(w, r)
		return
	}
	switch parts[1] {
	case "folders":
		s.apiCreateIMAPFolder(w, r, accountID)
	case "rebuild-search-index":
		s.apiRebuildIMAPAccountSearchIndex(w, r, accountID)
	case "purge-estimate":
		s.apiIMAPAccountPurgeEstimate(w, r, accountID)
	case "delete":
		s.apiDeleteIMAPAccount(w, r, accountID)
	default:
		http.NotFound(w, r)
	}
}

// apiRebuildIMAPAccountSearchIndex explicitly replaces full-text documents for
// every search-visible folder on one IMAP account. It is deliberately separate
// from ordinary sync: old mail can require remote raw-message hydration and
// should never begin that work merely because a scheduler pass ran.
func (s *Server) apiRebuildIMAPAccountSearchIndex(w http.ResponseWriter, r *http.Request, accountID int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncer == nil || s.syncer.Search == nil || s.syncRunner == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "Search indexing is not configured.")
		return
	}
	account, err := s.store.GetMailAccountForUser(r.Context(), cu.User.ID, accountID)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	summaries, err := s.store.ListMailboxesForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	mailboxes := make([]store.Mailbox, 0)
	for _, summary := range summaries {
		if summary.AccountID == account.ID && summary.IncludeInSearch {
			mailboxes = append(mailboxes, summary.Mailbox)
		}
	}
	if len(mailboxes) == 0 {
		writeAPIError(w, http.StatusBadRequest, "No search-visible folders are available to rebuild.")
		return
	}
	run, started, err := s.syncRunner.StartAccountSearchRebuildToCompletion(cu.User.ID, account, mailboxes, "Rebuilding full-text indexes", func(ctx context.Context, runID int64, progress *store.SyncProgress) error {
		for i, mailbox := range mailboxes {
			if err := s.rebuildMailboxSearchIndex(ctx, cu.User.ID, mailbox, runID, progress); err != nil {
				return err
			}
			progress.MailboxesDone = i + 1
			if err := s.store.UpdateSyncRunProgress(ctx, cu.User.ID, runID, *progress); err != nil {
				return err
			}
		}
		return nil
	})
	if !started && err == nil {
		writeAPIError(w, http.StatusConflict, "Rebuilding did not start. "+
			s.syncRunner.AccountSearchRebuildBlockReason(cu.User.ID, account.ID, mailboxes))
		return
	}
	if err != nil {
		s.apiError(w, r, http.StatusBadGateway, "could not start full-text reindexing", err)
		return
	}
	s.notifyUserChanged(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID})
}

// rebuildMailboxSearchIndex replaces one folder's local full-text documents.
// Callers must already hold the folder's runner reservation.
func (s *Server) rebuildMailboxSearchIndex(ctx context.Context, userID int64, mailbox store.Mailbox, runID int64, progress *store.SyncProgress) error {
	ctx = search.WithForegroundIndexing(ctx)
	log.Printf("rebuild mailbox search index stage=purge user_id=%d account_id=%d mailbox=%q", userID, mailbox.AccountID, mailbox.Name)
	purged, err := s.syncer.PurgeMailboxSearchIndexWithProgress(ctx, userID, mailbox.ID, runID, progress)
	if err != nil {
		return err
	}
	progress.LatestNewFrom = "rolltop:maintenance"
	progress.LatestNewSubject = "Rebuilding full-text index"
	if err := s.store.UpdateSyncRunProgress(ctx, userID, runID, *progress); err != nil {
		return err
	}
	log.Printf("rebuild mailbox search index stage=repair user_id=%d account_id=%d mailbox=%q purged=%d", userID, mailbox.AccountID, mailbox.Name, purged)
	indexed, err := s.syncer.RepairMailboxSearchIndex(ctx, userID, mailbox, runID, progress)
	if err == nil {
		log.Printf("rebuild mailbox search index complete user_id=%d account_id=%d mailbox=%q purged=%d indexed=%d", userID, mailbox.AccountID, mailbox.Name, purged, indexed)
	}
	return err
}

type createIMAPFolderInput struct {
	Name string `json:"name"`
}

func (s *Server) apiCreateIMAPFolder(w http.ResponseWriter, r *http.Request, accountID int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "IMAP sync is not configured.")
		return
	}
	account, err := s.store.GetMailAccountForUser(r.Context(), cu.User.ID, accountID)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	var in createIMAPFolderInput
	if !decodeJSON(w, r, &in) {
		return
	}
	mb, err := s.syncer.CreateRemoteFolder(r.Context(), cu.User.ID, accountID, in.Name)
	if err != nil {
		switch {
		case errors.Is(err, syncer.ErrFolderExists):
			writeAPIError(w, http.StatusConflict, err.Error())
		case errors.Is(err, syncer.ErrRemoteFolderCreateUnsupported):
			writeAPIError(w, http.StatusServiceUnavailable, "This IMAP connection cannot create folders.")
		default:
			writeAPIError(w, http.StatusBadGateway, err.Error())
		}
		return
	}
	s.notifyUserChanged(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true, "mailbox": apiMailboxFromStoreForAccount(mb, account)})
}

func (s *Server) apiIMAPAccountPurgeEstimate(w http.ResponseWriter, r *http.Request, accountID int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	estimate, err := s.accountPurgeEstimate(r.Context(), cu.User.ID, accountID)
	if err != nil {
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, estimate)
}

type deleteIMAPAccountInput struct {
	Confirm string `json:"confirm"`
}

func (s *Server) accountPurgeEstimate(ctx context.Context, userID, accountID int64) (map[string]any, error) {
	estimate, err := s.store.AccountPurgeEstimate(ctx, userID, accountID)
	if err != nil {
		return nil, err
	}
	searchCount := 0
	if s.search != nil {
		mailboxes, err := s.store.ListMailboxesForAccount(ctx, userID, accountID)
		if err != nil {
			return nil, err
		}
		for _, mailbox := range mailboxes {
			count, err := s.search.CountMailboxMessages(ctx, userID, mailbox.ID)
			if err != nil {
				return nil, err
			}
			searchCount += count
		}
	}
	return map[string]any{
		"account_id":         estimate.Account.ID,
		"account_name":       accountDeleteConfirmationName(estimate.Account),
		"account_email":      estimate.Account.Email,
		"mailbox_count":      estimate.MailboxCount,
		"message_count":      estimate.MessageCount,
		"blob_count":         estimate.BlobCount,
		"blob_bytes":         estimate.BlobBytes,
		"search_index_count": searchCount,
	}, nil
}

func accountDeleteConfirmationName(account store.MailAccount) string {
	if strings.TrimSpace(account.Label) != "" {
		return strings.TrimSpace(account.Label)
	}
	if strings.TrimSpace(account.Email) != "" {
		return strings.TrimSpace(account.Email)
	}
	return strings.TrimSpace(account.Host)
}

func (s *Server) apiDeleteIMAPAccount(w http.ResponseWriter, r *http.Request, accountID int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in deleteIMAPAccountInput
	if !decodeJSON(w, r, &in) {
		return
	}
	if s.imapAccountDeleting(cu.User.ID, accountID) {
		writeAPIError(w, http.StatusConflict, "That IMAP server is already being deleted.")
		return
	}
	account, err := s.store.GetMailAccountForUser(r.Context(), cu.User.ID, accountID)
	if err != nil {
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	expected := accountDeleteConfirmationName(account)
	if strings.TrimSpace(in.Confirm) != expected {
		writeAPIError(w, http.StatusBadRequest, "Confirmation did not match the IMAP server name.")
		return
	}
	if s.syncer == nil || s.syncRunner == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "Account deletion requires the local sync service.")
		return
	}
	mailboxes, err := s.store.ListMailboxesForAccount(r.Context(), cu.User.ID, accountID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, mailbox := range mailboxes {
		if s.syncRunner.IsAccountMailboxRunning(cu.User.ID, accountID, mailbox.Name) {
			writeAPIError(w, http.StatusConflict, "Sync or maintenance is already running for this IMAP server.")
			return
		}
	}
	estimate, err := s.accountPurgeEstimate(r.Context(), cu.User.ID, accountID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.markDeletingIMAPAccount(cu.User.ID, accountID)
	run, started, err := s.syncRunner.StartAccountMaintenance(cu.User.ID, account, mailboxes, "Deleting local IMAP account data", func(ctx context.Context, runID int64, progress *store.SyncProgress) error {
		defer s.clearDeletingIMAPAccount(cu.User.ID, accountID)
		if _, err := s.syncer.PurgeAccountLocalDataWithProgress(ctx, cu.User.ID, account, mailboxes, runID, progress); err != nil {
			return err
		}
		if err := s.store.ClearIdentityMailboxRefsForAccount(ctx, cu.User.ID, accountID); err != nil {
			return err
		}
		if err := s.store.DeleteMailAccountForUser(ctx, cu.User.ID, accountID); err != nil {
			return err
		}
		s.clearComposeIdentityCache(cu.User.ID)
		s.notifyUserChanged(cu.User.ID)
		return nil
	})
	if !started && err == nil {
		s.clearDeletingIMAPAccount(cu.User.ID, accountID)
		writeAPIError(w, http.StatusConflict, "Sync or maintenance is already running for this IMAP server.")
		return
	}
	if err != nil {
		s.clearDeletingIMAPAccount(cu.User.ID, accountID)
		s.apiError(w, r, http.StatusBadGateway, "Could not start IMAP server deletion.", err)
		return
	}
	s.notifyUserChanged(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID, "estimate": estimate})
}

// Gmail's IMAP and SMTP endpoints. Submission defaults to 587 and upgrades with
// STARTTLS rather than to 465, which opens TLS directly: Google serves both,
// but 465 is the port hosters block. Blocking outbound submission is how a
// provider keeps a compromised machine from emitting spam, and the rule is
// usually written against 25 and 465 while 587 -- the port meant for
// authenticated submission -- is left open. Defaulting to 465 therefore failed
// on such a network with a connection that timed out rather than an error
// anybody could act on.
//
// The submission port is a default rather than a pin, because the block runs
// both ways: a network that permits 465 and refuses 587 would otherwise be the
// same dead end with the ports swapped. The host stays pinned -- there is one
// Gmail submission host and no reason to type it.
const (
	gmailIMAPHost = "imap.gmail.com"
	gmailIMAPPort = 993
	gmailSMTPHost = "smtp.gmail.com"
	gmailSMTPPort = 587
	// gmailSMTPImplicitTLSPort is the other port Google serves, where TLS
	// opens before the greeting instead of after EHLO.
	gmailSMTPImplicitTLSPort = 465
)

func applyGmailEndpoints(in *accountSettingsInput) {
	in.Host = gmailIMAPHost
	in.Port = gmailIMAPPort
	in.UseTLS = true
	in.SMTPSameAsIMAP = false
	in.Password = ""
	applyGmailSMTPEndpoint(&in.SMTPHost, &in.SMTPPort, &in.SMTPUseTLS, &in.SMTPPassword)
}

// applyGmailSMTPEndpoint is shared with the standalone outgoing-server handler,
// which pins the same endpoint on a differently shaped input. Keeping one writer
// means a future change to the submission endpoint cannot reach only one of the
// two ways an outgoing server is created.
func applyGmailSMTPEndpoint(host *string, port *int, useTLS *bool, password *string) {
	*host = gmailSMTPHost
	*port = gmailSubmissionPort(*port)
	*useTLS = true
	*password = ""
}

// gmailSubmissionPort keeps the choice between Google's two submission ports
// and answers 587 for everything else. Narrowing it to the two rather than
// accepting the field as typed keeps the endpoint something the server knows
// is reachable at all: a Google account authenticates with a token against
// Google, so a third port would be a typo, not a setting.
func gmailSubmissionPort(port int) int {
	if port == gmailSMTPImplicitTLSPort {
		return gmailSMTPImplicitTLSPort
	}
	return gmailSMTPPort
}

// parseSyncStartDate accepts a calendar date or an empty value meaning "no
// limit". A date in the future would silently mirror nothing at all, which
// looks like a broken account rather than a setting, so it is refused.
func parseSyncStartDate(value string) (time.Time, string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, "", nil
	}
	parsed, err := time.ParseInLocation("2006-01-02", value, time.UTC)
	if err != nil {
		return time.Time{}, "Sync start date must be a date like 2024-01-31.", err
	}
	// A whole day of slack, because the date picker sends the browser's local
	// date: east of UTC "today" is already tomorrow here, and rejecting it would
	// refuse a date the user can legitimately see on their own calendar.
	if parsed.After(time.Now().UTC().AddDate(0, 0, 1)) {
		return time.Time{}, "Sync start date cannot be in the future.", store.ErrNotFound
	}
	return parsed, "", nil
}

// googleConnectionForAccount resolves a connection the signed-in user actually
// owns, and reports the reason in words the account form can show.
func (s *Server) googleConnectionForAccount(ctx context.Context, userID, connectionID int64) (store.GoogleConnection, string, error) {
	if connectionID <= 0 {
		return store.GoogleConnection{}, "Choose which connected Google account this mailbox uses.", store.ErrNotFound
	}
	if s.googleAuth == nil {
		return store.GoogleConnection{}, "Google sign-in is not configured on this server.", store.ErrNotFound
	}
	connection, err := s.googleAuth.Get(ctx, userID, connectionID)
	if err != nil {
		if store.IsNotFound(err) {
			return store.GoogleConnection{}, "That Google account is not connected any more.", err
		}
		return store.GoogleConnection{}, "", err
	}
	return connection, "", nil
}

// loginEndpoint is where a stored password is sent and how. A saved password
// belongs to the endpoint it was entered for: carrying it over to another one
// would hand it to whoever runs that server, and the person at the keyboard may
// know nothing but an open session.
type loginEndpoint struct {
	host     string
	port     int
	username string
	useTLS   bool
}

func (e loginEndpoint) same(other loginEndpoint) bool {
	return strings.EqualFold(strings.TrimSpace(e.host), strings.TrimSpace(other.host)) && e.port == other.port &&
		strings.TrimSpace(e.username) == strings.TrimSpace(other.username) && e.useTLS == other.useTLS
}

// lookupMailHost resolves a mail server's name. Tests replace it.
var lookupMailHost = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

// mailHostIsLocal says whether an account without TLS may be saved. A server on
// the local network often has a name that looks public, so a name LocalHost does
// not know is resolved. The connection asks again, about the address it reached.
func mailHostIsLocal(ctx context.Context, host string) bool {
	if netguard.LocalHost(host) {
		return true
	}
	host = strings.TrimSpace(host)
	if host == "" || net.ParseIP(strings.Trim(host, "[]")) != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addresses, err := lookupMailHost(ctx, host)
	if err != nil || len(addresses) == 0 {
		return false
	}
	for _, address := range addresses {
		if !netguard.LocalAddress(address.IP) {
			return false
		}
	}
	return true
}

// saveMailAccountFromInput normalizes account form data, preserves encrypted
// passwords when the user leaves password fields blank, and returns friendly
// validation text when the current master key cannot decrypt a saved password.
func (s *Server) saveMailAccountFromInput(ctx context.Context, userID int64, in accountSettingsInput) (store.MailAccount, string, error) {
	in.Email = strings.TrimSpace(in.Email)
	in.Label = strings.TrimSpace(in.Label)
	in.Host = strings.TrimSpace(in.Host)
	in.Username = strings.TrimSpace(in.Username)
	in.Mailbox = strings.TrimSpace(in.Mailbox)
	if in.Username == "" {
		in.Username = in.Email
	}
	if in.Label == "" {
		in.Label = firstNonEmpty(in.Email, in.Username, in.Host)
	}
	if in.Mailbox == "" {
		in.Mailbox = store.DefaultMailboxPattern
	}
	authType := store.NormalizeAuthType(in.AuthType)
	if authType == store.AuthTypeGoogleOAuth {
		// Gmail's endpoints are fixed, and a wrong host is the one mistake that
		// produces a confusing failure long after the form was submitted, so the
		// form does not get to supply them.
		applyGmailEndpoints(&in)
	}
	syncStartAt, message, err := parseSyncStartDate(in.SyncStartAt)
	if err != nil {
		return store.MailAccount{}, message, err
	}
	if in.SMTPSameAsIMAP && in.SMTPPort == 0 {
		in.SMTPPort = 587
	}
	if in.SMTPPort == 0 {
		in.SMTPPort = 587
	}
	if in.Port <= 0 || in.Port > 65535 || in.SMTPPort <= 0 || in.SMTPPort > 65535 {
		return store.MailAccount{}, "Ports must be valid TCP ports.", store.ErrNotFound
	}
	var existing store.MailAccount
	existingErr := store.ErrNotFound
	if in.ID > 0 {
		existing, existingErr = s.store.GetMailAccountForUser(ctx, userID, in.ID)
	}
	if existingErr != nil && !store.IsNotFound(existingErr) {
		return store.MailAccount{}, "", existingErr
	}
	encrypted := ""
	encryptedSMTP := ""
	if authType == store.AuthTypeGoogleOAuth {
		// The connection is looked up rather than trusted: the identifier comes
		// from the browser, and an account pointed at another tenant's
		// connection would authenticate as that tenant's mailbox.
		connection, message, err := s.googleConnectionForAccount(ctx, userID, in.GoogleConnectionID)
		if err != nil {
			return store.MailAccount{}, message, err
		}
		if in.Email == "" {
			in.Email = connection.GoogleEmail
		}
		if in.Label == "" {
			in.Label = connection.GoogleEmail
		}
		// The login name is the connected mailbox, never the address the user
		// typed. XOAUTH2 sends the name alongside the token and Google rejects
		// the pair when they disagree, so an account whose From address is an
		// alias would fail every login with a perfectly valid token.
		in.Username = connection.GoogleEmail
		in.SMTPUsername = connection.GoogleEmail
	} else {
		if in.Password == "" && existingErr == nil && existing.UsesGoogleOAuth() {
			// Switching an OAuth account back to a password cannot silently
			// reuse the empty password an OAuth row stores.
			return store.MailAccount{}, "Enter an IMAP password to switch this account off Google sign-in.", store.ErrNotFound
		}
		if !in.UseTLS && !mailHostIsLocal(ctx, in.Host) {
			return store.MailAccount{}, "Turn on TLS for this server (usually port 993). A password is only sent unencrypted to a server on your own network.", store.ErrNotFound
		}
		imapLogin := loginEndpoint{in.Host, in.Port, in.Username, in.UseTLS}
		if in.Password == "" && existingErr == nil && !imapLogin.same(loginEndpoint{existing.Host, existing.Port, existing.Username, existing.UseTLS}) {
			return store.MailAccount{}, "Enter the IMAP password again to change the server, port, username or encryption.", store.ErrNotFound
		}
		if in.Password == "" && existingErr == nil {
			if _, err := mmcrypto.DecryptString(s.masterKey, existing.EncryptedPassword); err != nil {
				return store.MailAccount{}, "Saved IMAP password cannot be decrypted with the current master key. Re-enter the IMAP password.", err
			}
			encrypted = existing.EncryptedPassword
		} else if in.Password != "" {
			var err error
			encrypted, err = mmcrypto.EncryptString(s.masterKey, in.Password)
			if err != nil {
				return store.MailAccount{}, "", err
			}
		} else {
			return store.MailAccount{}, "IMAP password is required for a new account.", store.ErrNotFound
		}
		if in.SMTPSameAsIMAP {
			// The mailbox's own password goes out, whatever else was submitted.
			in.SMTPHost, in.SMTPUsername, in.SMTPUseTLS, in.SMTPPassword = in.Host, in.Username, in.UseTLS, ""
		}
		if in.SMTPPassword == "" && existingErr == nil {
			smtpLogin := loginEndpoint{
				firstNonEmpty(strings.TrimSpace(in.SMTPHost), in.Host), in.SMTPPort,
				firstNonEmpty(strings.TrimSpace(in.SMTPUsername), in.Username), in.SMTPUseTLS,
			}
			switch {
			case smtpLogin.same(loginEndpoint{existing.SMTPHost, existing.SMTPPort, existing.SMTPUsername, existing.SMTPUseTLS}):
				encryptedSMTP = existing.EncryptedSMTPPassword
			case in.Password == "":
				return store.MailAccount{}, "Enter the password again to change the outgoing server, port, username or encryption.", store.ErrNotFound
			}
		}
		if encryptedSMTP == "" && in.SMTPPassword == "" {
			encryptedSMTP = encrypted
		}
		if in.SMTPPassword != "" {
			var err error
			encryptedSMTP, err = mmcrypto.EncryptString(s.masterKey, in.SMTPPassword)
			if err != nil {
				return store.MailAccount{}, "", err
			}
		}
		if in.SMTPSameAsIMAP {
			encryptedSMTP = encrypted
		}
	}
	account := store.MailAccount{
		ID:                    in.ID,
		UserID:                userID,
		Email:                 in.Email,
		Label:                 in.Label,
		Host:                  in.Host,
		Port:                  in.Port,
		Username:              in.Username,
		EncryptedPassword:     encrypted,
		UseTLS:                in.UseTLS,
		SMTPHost:              in.SMTPHost,
		SMTPPort:              in.SMTPPort,
		SMTPUsername:          in.SMTPUsername,
		EncryptedSMTPPassword: encryptedSMTP,
		SMTPUseTLS:            in.SMTPUseTLS,
		Mailbox:               in.Mailbox,
		SyncIntervalMinutes:   in.SyncIntervalMinutes,
		AuthType:              authType,
		GoogleConnectionID:    in.GoogleConnectionID,
		SyncStartAt:           syncStartAt,
	}
	if in.ID == 0 {
		saved, err := s.store.CreateMailAccount(ctx, account)
		return saved, "", err
	}
	saved, err := s.store.UpsertMailAccount(ctx, account)
	return saved, "", err
}

// ensureMailAccountOnboarding fills in the expected single-address startup graph:
// a matching SMTP server when none exists, a Me contact for the account email, and
// downstream identity rows through store-level sync helpers.
//
// created says whether this save added the mailbox rather than edited one that
// existed. Only a new mailbox gets an identity: running that part on every edit
// would hand back an identity the user removed the next time they changed the
// account's password or sync interval.
func (s *Server) ensureMailAccountOnboarding(ctx context.Context, user store.User, account store.MailAccount, created bool) error {
	smtpAccounts, err := s.store.ListSMTPAccountsForUser(ctx, user.ID)
	if err != nil {
		return err
	}
	if len(smtpAccounts) == 0 {
		outgoing := store.SMTPAccount{
			UserID:   user.ID,
			Label:    firstNonEmpty(account.Label, account.Email, account.Username),
			Host:     inferredSMTPHost(account),
			Port:     firstPositive(account.SMTPPort, 587),
			Username: firstNonEmpty(account.SMTPUsername, account.Username, account.Email),
			UseTLS:   account.SMTPUseTLS,
		}
		// An OAuth account has no password to copy, and requiring one here would
		// leave a Google mailbox able to receive but not send.
		if account.UsesGoogleOAuth() {
			outgoing.AuthType = store.AuthTypeGoogleOAuth
			outgoing.GoogleConnectionID = account.GoogleConnectionID
		} else {
			outgoing.EncryptedPassword = firstNonEmpty(
				strings.TrimSpace(account.EncryptedSMTPPassword), strings.TrimSpace(account.EncryptedPassword))
			if outgoing.EncryptedPassword == "" {
				return s.finishMailAccountOnboarding(ctx, user, account, created)
			}
		}
		if _, err := s.store.CreateSMTPAccount(ctx, outgoing); err != nil {
			return err
		}
	}
	return s.finishMailAccountOnboarding(ctx, user, account, created)
}

func (s *Server) finishMailAccountOnboarding(ctx context.Context, user store.User, account store.MailAccount, created bool) error {
	if _, err := s.store.EnsureMeContactForEmail(ctx, user.ID, account.Email, firstNonEmpty(user.Name, account.Label, account.Email)); err != nil && !store.IsNotFound(err) {
		return err
	}
	// A mailbox the user just added is one they mean to send from, so this is
	// the one place besides the identity editor that adds an identity. Every
	// other address on their own contact card stays out of the From menu, and
	// an edit of an existing mailbox adds nothing at all.
	if created {
		if err := s.store.EnsureMailIdentityForEmail(ctx, user.ID, account.Email); err != nil && !store.IsNotFound(err) {
			return err
		}
	}
	return s.store.EnsureMailIdentityMailboxDefaults(ctx, user.ID)
}

// inferredSMTPHost converts common imap.example.com hosts to smtp.example.com
// during onboarding unless the user provided a distinct SMTP host.
func inferredSMTPHost(account store.MailAccount) string {
	host := strings.TrimSpace(account.SMTPHost)
	if host == "" || strings.EqualFold(host, strings.TrimSpace(account.Host)) {
		if inferred := inferSMTPHostFromIMAP(strings.TrimSpace(account.Host)); inferred != "" {
			return inferred
		}
	}
	return host
}

func inferSMTPHostFromIMAP(host string) string {
	lower := strings.ToLower(strings.TrimSpace(host))
	if strings.HasPrefix(lower, "imap.") && len(host) > len("imap.") {
		return "smtp." + host[len("imap."):]
	}
	return strings.TrimSpace(host)
}

func firstPositive(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

func (s *Server) apiSMTPAccountPath(w http.ResponseWriter, r *http.Request, path string) {
	head, rest, _ := strings.Cut(strings.Trim(path, "/"), "/")
	id, err := strconv.ParseInt(head, 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	switch rest {
	case "":
		if r.Method != http.MethodDelete {
			methodNotAllowed(w)
			return
		}
		s.apiDeleteSMTPAccount(w, r, id)
	case "test":
		s.apiTestSMTPAccount(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) apiDeleteSMTPAccount(w http.ResponseWriter, r *http.Request, accountID int64) {
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if err := s.store.DeleteSMTPAccountForUser(r.Context(), cu.User.ID, accountID); err != nil {
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	s.clearComposeIdentityCache(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true})
}

// apiSMTPAccount saves an outgoing server. Identities are managed separately so
// multiple Me addresses can point at the same SMTP account.
func (s *Server) apiSMTPAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in struct {
		ID                 int64  `json:"id"`
		Label              string `json:"label"`
		Host               string `json:"host"`
		Port               int    `json:"port"`
		Username           string `json:"username"`
		Password           string `json:"password"`
		UseTLS             bool   `json:"use_tls"`
		AuthType           string `json:"auth_type"`
		GoogleConnectionID int64  `json:"google_connection_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	authType := store.NormalizeAuthType(in.AuthType)
	if authType == store.AuthTypeGoogleOAuth {
		// Same reasoning as the incoming side: the endpoint is fixed, the
		// connection has to belong to this tenant, and the login name is the
		// connected mailbox rather than anything the form supplied.
		applyGmailSMTPEndpoint(&in.Host, &in.Port, &in.UseTLS, &in.Password)
		connection, message, err := s.googleConnectionForAccount(r.Context(), cu.User.ID, in.GoogleConnectionID)
		if err != nil {
			if message == "" {
				s.serverError(w, r, err)
				return
			}
			writeAPIError(w, http.StatusBadRequest, message)
			return
		}
		in.Username = connection.GoogleEmail
	}
	if in.Port <= 0 || in.Port > 65535 {
		writeAPIError(w, http.StatusBadRequest, "Port must be a valid TCP port.")
		return
	}
	encrypted := ""
	if in.ID > 0 && authType != store.AuthTypeGoogleOAuth {
		existing, err := s.store.GetSMTPAccountForUser(r.Context(), cu.User.ID, in.ID)
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		// An OAuth row stores no password, so carrying its empty value over
		// would save a password account that can never authenticate and only
		// fails at the next send.
		if existing.UsesGoogleOAuth() && in.Password == "" {
			writeAPIError(w, http.StatusBadRequest, "Enter a password to switch this server off Google sign-in.")
			return
		}
		if existing.EncryptedPassword != "" && in.Password == "" &&
			!(loginEndpoint{in.Host, in.Port, in.Username, in.UseTLS}).same(loginEndpoint{existing.Host, existing.Port, existing.Username, existing.UseTLS}) {
			writeAPIError(w, http.StatusBadRequest, "Enter the SMTP password again to change the server, port, username or encryption.")
			return
		}
		encrypted = existing.EncryptedPassword
	}
	if in.Password != "" {
		var err error
		encrypted, err = mmcrypto.EncryptString(s.masterKey, in.Password)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	account, err := s.store.UpsertSMTPAccount(r.Context(), store.SMTPAccount{
		ID:                 in.ID,
		UserID:             cu.User.ID,
		Label:              in.Label,
		Host:               in.Host,
		Port:               in.Port,
		Username:           in.Username,
		EncryptedPassword:  encrypted,
		UseTLS:             in.UseTLS,
		AuthType:           authType,
		GoogleConnectionID: in.GoogleConnectionID,
	})
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "Could not save SMTP account.")
		return
	}
	s.clearComposeIdentityCache(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true, "smtp_account": apiSMTPAccountFromStore(account)})
}

// apiMailIdentity creates or updates a Me-contact-backed outgoing identity:
// server choices, display name, primary flag, folder choices, and signature line.
func (s *Server) apiMailIdentity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in apiMailIdentity
	if !decodeJSON(w, r, &in) {
		return
	}
	identityInput := store.MailIdentity{
		ID:               in.ID,
		SMTPAccountID:    in.SMTPAccountID,
		IMAPAccountID:    in.IMAPAccountID,
		SentMailboxID:    in.SentMailboxID,
		DraftsMailboxID:  in.DraftsMailboxID,
		ArchiveMailboxID: in.ArchiveMailboxID,
		Email:            in.Email,
		DisplayName:      in.DisplayName,
		Signature:        in.Signature,
		AutocryptEnabled: in.AutocryptEnabled,
		IsPrimary:        in.IsPrimary,
	}
	var identity store.MailIdentity
	var err error
	if in.ID == 0 {
		identity, err = s.store.CreateMailIdentityForUser(r.Context(), cu.User.ID, identityInput)
	} else {
		identity, err = s.store.UpdateMailIdentityForUser(r.Context(), cu.User.ID, identityInput)
	}
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "Could not save identity.")
		return
	}
	s.clearComposeIdentityCache(cu.User.ID)
	// An identity carries this account's Archive folder, which is what the
	// Inbox list hides, so its cached pages have to be rebuilt.
	s.noteMailListChanged(cu.User.ID)
	if s.events != nil {
		s.events.Notify(cu.User.ID)
	}
	identities, err := s.store.ListMailIdentitiesForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "identity": apiMailIdentityFromStore(identity), "identities": apiMailIdentitiesFromStore(identities)})
}

// apiMailIdentityPath handles the per-identity routes. Deleting one is how a
// user gets rid of a From address they never asked for -- an identity older
// versions derived from an address on their own contact card.
func (s *Server) apiMailIdentityPath(w http.ResponseWriter, r *http.Request, path string) {
	id, err := strconv.ParseInt(strings.Trim(path, "/"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if err := s.store.DeleteMailIdentityForUser(r.Context(), cu.User.ID, id); err != nil {
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	s.clearComposeIdentityCache(cu.User.ID)
	// The deleted identity carried an Archive folder the Inbox list hides, so
	// the cached pages have to be rebuilt the same way saving one does.
	s.noteMailListChanged(cu.User.ID)
	if s.events != nil {
		s.events.Notify(cu.User.ID)
	}
	identities, err := s.store.ListMailIdentitiesForUser(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "identities": apiMailIdentitiesFromStore(identities)})
}

func (s *Server) apiAccountSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncRunner == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "Sync is not configured.")
		return
	}
	// The reader asked, so a folder waiting out earlier failures is tried now.
	s.syncer.RetryMailboxesNow(cu.User.ID, 0)
	// The admission wait is bounded by the request context: a tenant whose
	// foreground operation holds the exclusive-writer barrier must not hang
	// this handler (and its HTTP worker) for as long as that operation runs.
	if !s.syncRunner.StartWithinContext(r.Context(), cu.User.ID) {
		if s.syncRunner.IsRunning(cu.User.ID) {
			writeAPIError(w, http.StatusConflict, "Sync is already running for this account.")
			return
		}
		writeAPIError(w, http.StatusConflict, "Sync could not start because another mail operation is holding this account. Try again shortly.")
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// apiAccountFolder handles small folder-setting actions from the settings page.
// It keeps each mailbox user-scoped, and when search visibility changes it starts
// an asynchronous index reconcile rather than blocking the request.
func (s *Server) apiAccountFolder(w http.ResponseWriter, r *http.Request, rest string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	mailboxID, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || mailboxID <= 0 {
		http.NotFound(w, r)
		return
	}
	mb, err := s.store.GetMailboxForUser(r.Context(), cu.User.ID, mailboxID)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	action := parts[1]
	if len(parts) == 3 && parts[1] == "search-index" && parts[2] == "purge" {
		action = "purge-search-index"
	} else if len(parts) == 3 && parts[1] == "search-index" && parts[2] == "rebuild" {
		action = "rebuild-search-index"
	} else if len(parts) == 3 && parts[1] == "local-references" && parts[2] == "purge" {
		action = "purge-local-references"
	} else if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	switch action {
	case "mode":
		var in struct {
			SyncMode string `json:"sync_mode"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		if err := s.store.UpdateMailboxSyncMode(r.Context(), cu.User.ID, mailboxID, in.SyncMode); err != nil {
			s.serverError(w, r, err)
			return
		}
		s.notifyUserChanged(cu.User.ID)
		writeJSON(w, map[string]any{"ok": true})
	case "settings":
		var in struct {
			SyncMode        string `json:"sync_mode"`
			Role            string `json:"role"`
			Icon            string `json:"icon"`
			ShowInSidebar   bool   `json:"show_in_sidebar"`
			ShowInAllMail   bool   `json:"show_in_all_mail"`
			IncludeInSearch bool   `json:"include_in_search"`
		}
		if !decodeJSON(w, r, &in) {
			return
		}
		previousInclude := mb.IncludeInSearch
		settings := store.MailboxSettings{
			SyncMode:        in.SyncMode,
			Role:            in.Role,
			Icon:            in.Icon,
			ShowInSidebar:   in.ShowInSidebar,
			ShowInAllMail:   in.ShowInAllMail,
			IncludeInSearch: in.IncludeInSearch,
		}
		var run store.SyncRun
		queued := false
		if previousInclude != in.IncludeInSearch {
			if s.syncer == nil || s.syncer.Search == nil || s.syncRunner == nil {
				writeAPIError(w, http.StatusServiceUnavailable, "Search indexing is not configured.")
				return
			}
			label := "Disabling full-text search"
			if in.IncludeInSearch {
				label = "Enabling full-text search"
			}
			var started bool
			run, started, err = s.syncRunner.StartMailboxMaintenanceWithSetup(cu.User.ID, mb, label,
				func(ctx context.Context) error {
					return s.store.UpdateMailboxSettings(ctx, cu.User.ID, mailboxID, settings)
				},
				func(ctx context.Context, _ int64, _ *store.SyncProgress) error {
					return s.syncer.ReconcileMailboxSearchIndex(search.WithForegroundIndexing(ctx), cu.User.ID, mailboxID, in.IncludeInSearch)
				},
			)
			if !started && err == nil {
				writeAPIError(w, http.StatusConflict, "Sync or search-index maintenance is already running for this folder.")
				return
			}
			queued = err == nil
		} else {
			err = s.store.UpdateMailboxSettings(r.Context(), cu.User.ID, mailboxID, settings)
		}
		if err != nil {
			if errors.Is(err, store.ErrDuplicateMailboxRole) {
				writeAPIError(w, http.StatusConflict, err.Error())
				return
			}
			if errors.Is(err, store.ErrInvalidMailboxSettings) {
				writeAPIError(w, http.StatusBadRequest, err.Error())
				return
			}
			s.serverError(w, r, err)
			return
		}
		s.notifyUserChanged(cu.User.ID)
		response := map[string]any{"ok": true}
		if queued {
			response["queued"] = true
			response["run_id"] = run.ID
		}
		writeJSON(w, response)
	case "sync":
		effectiveMode := mb.SyncMode
		if effectiveMode == "inherit" {
			if mode, err := s.store.EffectiveMailboxSyncMode(r.Context(), cu.User.ID, mb.AccountID, mb); err == nil {
				effectiveMode = mode
			}
		}
		if strings.EqualFold(effectiveMode, "never") {
			writeAPIError(w, http.StatusBadRequest, "That folder is set to never sync.")
			return
		}
		if s.syncRunner == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "Sync is not configured.")
			return
		}
		s.syncer.RetryMailboxesNow(cu.User.ID, mb.AccountID, mb.Name)
		if !s.syncRunner.QueueAccountMailboxes(cu.User.ID, mb.AccountID, []string{mb.Name}) {
			writeAPIError(w, http.StatusServiceUnavailable, "Sync could not be queued.")
			return
		}
		writeJSON(w, map[string]any{"ok": true, "queued": true})
	case "purge-search-index":
		if s.syncer == nil || s.syncer.Search == nil || s.syncRunner == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "Search indexing is not configured.")
			return
		}
		run, started, err := s.syncRunner.StartMailboxMaintenance(cu.User.ID, mb, "Purging full-text index", func(ctx context.Context, runID int64, progress *store.SyncProgress) error {
			_, err := s.syncer.PurgeMailboxSearchIndexWithProgress(ctx, cu.User.ID, mb.ID, runID, progress)
			return err
		})
		if !started && err == nil {
			writeAPIError(w, http.StatusConflict, "Sync or purge is already running for this folder.")
			return
		}
		if err != nil {
			s.apiError(w, r, http.StatusBadGateway, "could not start search index purge", err)
			return
		}
		s.notifyUserChanged(cu.User.ID)
		writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID})
	case "rebuild-search-index":
		if !mb.IncludeInSearch {
			writeAPIError(w, http.StatusBadRequest, "Full-text search is disabled for this folder.")
			return
		}
		if s.syncer == nil || s.syncer.Search == nil || s.syncRunner == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "Search indexing is not configured.")
			return
		}
		run, started, err := s.syncRunner.StartMailboxSearchRebuildToCompletion(cu.User.ID, mb, "Rebuilding full-text index", func(ctx context.Context, runID int64, progress *store.SyncProgress) error {
			return s.rebuildMailboxSearchIndex(ctx, cu.User.ID, mb, runID, progress)
		})
		if !started && err == nil {
			writeAPIError(w, http.StatusConflict, "Sync or rebuild is already running for this folder.")
			return
		}
		if err != nil {
			s.apiError(w, r, http.StatusBadGateway, "could not start search index rebuild", err)
			return
		}
		s.notifyUserChanged(cu.User.ID)
		writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID})
	case "purge-local-references":
		if s.syncer == nil || s.syncRunner == nil {
			writeAPIError(w, http.StatusServiceUnavailable, "Sync is not configured.")
			return
		}
		run, started, err := s.syncRunner.StartMailboxMaintenance(cu.User.ID, mb, "Purging local references and full-text index", func(ctx context.Context, runID int64, progress *store.SyncProgress) error {
			_, err := s.syncer.PurgeMailboxLocalReferencesWithProgress(ctx, cu.User.ID, mb.ID, runID, progress)
			return err
		})
		if !started && err == nil {
			writeAPIError(w, http.StatusConflict, "Sync or purge is already running for this folder.")
			return
		}
		if err != nil {
			s.apiError(w, r, http.StatusBadGateway, "could not start local references purge", err)
			return
		}
		s.notifyUserChanged(cu.User.ID)
		writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID})
	default:
		http.NotFound(w, r)
	}
}
