// File overview: IMAP fetching, mailbox listing, and mailbox watch implementation.

package imapclient

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-imap/responses"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/googletoken"
	"rolltop/backend/netguard"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
	"rolltop/backend/xoauth2"
)

const (
	idleCycleDuration         = 29 * time.Minute
	idleStopGrace             = 5 * time.Second
	defaultIMAPCommandTimeout = 60 * time.Second
	defaultFetchBatchSize     = 10
	// defaultFetchBatchBytes bounds the raw bodies one fetch batch may hold.
	// Message count alone does not: ten ordinary mails are a megabyte, ten mails
	// carrying video attachments are gigabytes, and the sync path holds a whole
	// batch until its last message has been stored so the IMAP command deadline
	// cannot expire while messages are being written.
	defaultFetchBatchBytes = 16 * 1024 * 1024
	// uidSizeProbeWindow bounds one metadata probe. It covers many more UIDs than
	// a body batch can hold, because the probe transfers a few dozen bytes per
	// message and one extra command per two hundred is not worth saving. The
	// window also bounds the size map the probe returns, which is why a
	// contiguous run that would encode as a single short range is split anyway.
	uidSizeProbeWindow = 200
	// maxUIDProbeCommandBytes bounds the encoded UID set instead of counting
	// UIDs, because that is what RFC 2683 advises keeping short. A contiguous
	// window collapses into one range and never approaches it; a sparse repair
	// set of seven-digit UIDs would, so it is split until it fits.
	maxUIDProbeCommandBytes = 800
	// assumedMessageBytes stands in for a size the server did not report. It is
	// the batch budget divided by the default batch size, so an unhelpful server
	// simply gets the count-based batching this fetcher has always used.
	assumedMessageBytes = defaultFetchBatchBytes / defaultFetchBatchSize
)

var errIdleStopTimeout = errors.New("IDLE session did not stop cleanly")

// errFetchStalled reports a fetch whose connection stopped delivering bytes
// for a whole idle window. It is a transport verdict about this attempt, not
// about the batch: data was not flowing, so waiting longer had nothing to wait
// for. The sentinel lives in syncer so ClassifyRemoteError can treat a stall as
// transient (imapclient already imports syncer; the reverse would be a cycle);
// this alias keeps the local name for call sites and tests.
var errFetchStalled = syncer.ErrFetchStalled

// connActivity timestamps the last byte a connection delivered. The fetch
// watchdog reads it to tell a slow link that is still making progress from a
// dead one: a flat per-command deadline failed any batch a link could not
// finish in time, deterministically, every retry.
type connActivity struct {
	lastRead atomic.Int64
}

func (a *connActivity) touch() {
	a.lastRead.Store(time.Now().UnixNano())
}

func (a *connActivity) idleFor() time.Duration {
	last := a.lastRead.Load()
	if last == 0 {
		return 0
	}
	return time.Since(time.Unix(0, last))
}

// activityConn stamps connActivity on every successful read.
type activityConn struct {
	net.Conn
	activity *connActivity
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.activity.touch()
	}
	return n, err
}

// connActivityRegistry maps a client to its connection's activity tracker.
// Entries are removed in terminateClient, which every connection in this
// package goes through when it is dropped.
var connActivityRegistry sync.Map

// Fetcher implements syncer.Fetcher using go-imap and encrypted Rolltop account credentials.
type Fetcher struct {
	MasterKey []byte
	Timeout   time.Duration
	BatchSize uint32
	// BatchBytes caps the raw bodies one batch may hold. Zero selects
	// defaultFetchBatchBytes; a batch always fetches at least one message, so a
	// message larger than this is fetched on its own rather than skipped.
	BatchBytes int64
	// Tokens mints Google access tokens for accounts that authenticate with
	// OAuth. It is an interface rather than the manager itself so this package
	// stays independent of the OAuth implementation and can be tested without
	// one. A nil value only fails accounts that actually need it.
	Tokens googletoken.TokenSource
}

// ServerCapabilities contains the authenticated IMAP extensions used by
// copy-only remote synchronization.
type ServerCapabilities struct {
	IDLE    bool
	UIDPlus bool
}

type capabilitySupporter interface {
	Support(string) (bool, error)
}

// ProbeCapabilities authenticates before checking capabilities because an
// IMAP server may advertise a different extension set after LOGIN.
func (f *Fetcher) ProbeCapabilities(ctx context.Context, account store.MailAccount) (ServerCapabilities, error) {
	if err := ctx.Err(); err != nil {
		return ServerCapabilities{}, err
	}
	if f == nil {
		return ServerCapabilities{}, errors.New("probe IMAP capabilities requires a fetcher")
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return ServerCapabilities{}, err
	}
	defer release()
	capabilities, err := probeCapabilities(c)
	if err != nil {
		return ServerCapabilities{}, err
	}
	if err := ctx.Err(); err != nil {
		return ServerCapabilities{}, err
	}
	return capabilities, nil
}

func probeCapabilities(supporter capabilitySupporter) (ServerCapabilities, error) {
	if supporter == nil {
		return ServerCapabilities{}, errors.New("probe IMAP capabilities requires a client")
	}
	idle, err := supporter.Support("IDLE")
	if err != nil {
		return ServerCapabilities{}, fmt.Errorf("check IMAP IDLE support: %w", err)
	}
	uidPlus, err := supporter.Support("UIDPLUS")
	if err != nil {
		return ServerCapabilities{}, fmt.Errorf("check IMAP UIDPLUS support: %w", err)
	}
	return ServerCapabilities{IDLE: idle, UIDPlus: uidPlus}, nil
}

// ListMailboxes logs in, lists selectable folders, and returns only names. It does
// not create local rows; sync.Service decides which folders belong to the user DB.
func (f *Fetcher) ListMailboxes(ctx context.Context, account store.MailAccount) ([]syncer.MailboxInfo, error) {
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return nil, err
	}
	releaseOwned := true
	defer func() {
		if releaseOwned {
			release()
		}
	}()

	mailboxes := make(chan *imap.MailboxInfo, 50)
	done := make(chan error, 1)
	go func() {
		done <- c.List("", "*", mailboxes)
	}()

	var out []syncer.MailboxInfo
	for mb := range mailboxes {
		if ctx.Err() != nil {
			// A server with more folders than the channel buffer holds would
			// otherwise leave c.List blocked on the next send forever. Hand off
			// draining and the client release to the background so the reader
			// goroutine can finish and the connection is only pooled once idle.
			releaseOwned = false
			drainAndRelease(mailboxes, done, release)
			return nil, ctx.Err()
		}
		info, ok := mailboxDiscoveryInfo(mb)
		if !ok {
			continue
		}
		out = append(out, info)
	}
	if err := <-done; err != nil {
		return nil, fmt.Errorf("list mailboxes: %w", err)
	}
	return out, nil
}

func mailboxDiscoveryInfo(mailbox *imap.MailboxInfo) (syncer.MailboxInfo, bool) {
	if mailbox == nil || hasAttr(mailbox.Attributes, imap.NoSelectAttr) {
		return syncer.MailboxInfo{}, false
	}
	return syncer.MailboxInfo{Name: mailbox.Name, Attributes: append([]string(nil), mailbox.Attributes...)}, true
}

// drainAndRelease finishes a fetch its caller is abandoning early. go-imap
// streams results into a buffered channel and only returns — reporting on
// done — once it has written them all, so a caller that stops reading on a
// cancelled context or a read error would leave that reader goroutine blocked
// forever on a full channel. Releasing the session client while the reader
// still holds the connection is just as wrong: it hands a connection that is
// mid-command back to the session pool for the next operation to reuse. This
// drains the channel in the background so the reader can finish, waits for it
// via done, and only then releases the client.
func drainAndRelease[T any](messages <-chan T, done <-chan error, release func()) {
	go func() {
		for range messages {
		}
		<-done
		release()
	}()
}

type trainingCandidateClient interface {
	Select(name string, readOnly bool) (*imap.MailboxStatus, error)
	UidSearch(criteria *imap.SearchCriteria) ([]uint32, error)
	UidFetch(seqset *imap.SeqSet, items []imap.FetchItem, ch chan *imap.Message) error
}

// SearchTrainingCandidates performs a read-only UID search and fetches only
// flags, dates, sizes, and envelope fields for the newest bounded matches. It
// does not fetch a message body or write any local/remote state.
func (f *Fetcher) SearchTrainingCandidates(ctx context.Context, account store.MailAccount, mailbox string, query syncer.TrainingCandidateQuery) (syncer.TrainingCandidateSearch, error) {
	if err := ctx.Err(); err != nil {
		return syncer.TrainingCandidateSearch{}, err
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return syncer.TrainingCandidateSearch{}, err
	}
	defer release()
	return f.searchTrainingCandidates(ctx, c, mailbox, query)
}

func (f *Fetcher) searchTrainingCandidates(ctx context.Context, c trainingCandidateClient, mailbox string, query syncer.TrainingCandidateQuery) (syncer.TrainingCandidateSearch, error) {
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" {
		return syncer.TrainingCandidateSearch{}, errors.New("search training candidates requires a mailbox name")
	}
	if !query.Since.IsZero() && !query.Before.IsZero() && !query.Before.After(query.Since) {
		return syncer.TrainingCandidateSearch{}, errors.New("training candidate before date must be after since date")
	}
	limit := query.Limit
	if limit <= 0 || limit > syncer.MaxTrainingCandidateCount {
		limit = syncer.MaxTrainingCandidateCount
	}
	selected, err := c.Select(mailbox, true)
	if err != nil {
		return syncer.TrainingCandidateSearch{}, fmt.Errorf("select mailbox %q read-only for training search: %w", mailbox, err)
	}
	if selected == nil || selected.Messages == 0 {
		return syncer.TrainingCandidateSearch{}, nil
	}
	criteria := trainingCandidateSearchCriteria(query)
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return syncer.TrainingCandidateSearch{}, fmt.Errorf("search training candidates in mailbox %q: %w", mailbox, err)
	}
	allUIDs := normalizeUIDList(uids)
	out := syncer.TrainingCandidateSearch{Matched: len(allUIDs)}
	uids = newestTrainingUIDs(allUIDs, limit)
	return f.fetchTrainingMetadata(ctx, c, mailbox, uids, out)
}

func trainingCandidateSearchCriteria(query syncer.TrainingCandidateQuery) *imap.SearchCriteria {
	criteria := imap.NewSearchCriteria()
	criteria.Since = query.Since
	criteria.Before = query.Before
	if query.SeenOnly {
		criteria.WithFlags = append(criteria.WithFlags, imap.SeenFlag)
	}
	return criteria
}

func newestTrainingUIDs(uids []uint32, limit int) []uint32 {
	uids = normalizeUIDList(uids)
	if len(uids) > limit {
		uids = uids[len(uids)-limit:]
	}
	out := append([]uint32(nil), uids...)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

func (f *Fetcher) fetchTrainingMetadata(ctx context.Context, c trainingCandidateClient, mailbox string, uids []uint32, out syncer.TrainingCandidateSearch) (syncer.TrainingCandidateSearch, error) {
	if len(uids) == 0 {
		return out, nil
	}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchEnvelope, imap.FetchInternalDate, imap.FetchRFC822Size, imap.FetchFlags}
	for i := 0; i < len(uids); i += f.trainingBatchSize() {
		if err := ctx.Err(); err != nil {
			return syncer.TrainingCandidateSearch{}, err
		}
		end := i + f.trainingBatchSize()
		if end > len(uids) {
			end = len(uids)
		}
		requested := uids[i:end]
		seqset := new(imap.SeqSet)
		seqset.AddNum(requested...)
		messages := make(chan *imap.Message, len(requested))
		done := make(chan error, 1)
		go func() {
			done <- c.UidFetch(seqset, items, messages)
		}()
		byUID := make(map[uint32]syncer.TrainingCandidateMetadata, len(requested))
		var batchErr error
		for msg := range messages {
			if msg == nil || msg.Uid == 0 {
				continue
			}
			metadata := syncer.TrainingCandidateMetadata{
				Mailbox:      mailbox,
				UID:          msg.Uid,
				InternalDate: msg.InternalDate,
				Size:         int64(msg.Size),
				Flags:        append([]string(nil), msg.Flags...),
			}
			if msg.Envelope != nil {
				metadata.Date = msg.Envelope.Date
				metadata.Subject = msg.Envelope.Subject
				metadata.From = trainingAddresses(msg.Envelope.From)
				metadata.To = trainingAddresses(msg.Envelope.To)
				metadata.MessageID = msg.Envelope.MessageId
			}
			if _, exists := byUID[msg.Uid]; exists {
				if batchErr == nil {
					batchErr = fmt.Errorf("IMAP server returned training UID %d more than once", msg.Uid)
				}
				continue
			}
			byUID[msg.Uid] = metadata
		}
		if err := <-done; err != nil {
			return syncer.TrainingCandidateSearch{}, fmt.Errorf("fetch training metadata mailbox %q UID batch %s: %w", mailbox, describeBatch(requested), err)
		}
		if batchErr != nil {
			return syncer.TrainingCandidateSearch{}, batchErr
		}
		if err := ctx.Err(); err != nil {
			return syncer.TrainingCandidateSearch{}, err
		}
		for _, uid := range requested {
			metadata, ok := byUID[uid]
			if !ok {
				return syncer.TrainingCandidateSearch{}, fmt.Errorf("IMAP server omitted training metadata mailbox %q UID %d", mailbox, uid)
			}
			out.Candidates = append(out.Candidates, metadata)
		}
	}
	return out, nil
}

func trainingAddresses(addresses []*imap.Address) []string {
	out := make([]string, 0, len(addresses))
	for _, address := range addresses {
		if address == nil {
			continue
		}
		value := strings.TrimSpace(address.Address())
		if value != "" && value != "@" {
			out = append(out, value)
		}
	}
	return out
}

// FetchTrainingCandidates downloads a caller-selected, bounded UID set using a
// 512 KiB BODY.PEEK partial. The mailbox is selected read-only and the payloads
// are delivered only to the callback; this method does not persist them.
func (f *Fetcher) FetchTrainingCandidates(ctx context.Context, account store.MailAccount, mailbox string, uids []uint32, handle func(syncer.TrainingCandidate) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" {
		return errors.New("fetch training candidates requires a mailbox name")
	}
	if handle == nil {
		return errors.New("fetch training candidates requires a handler")
	}
	var err error
	uids, err = normalizeTrainingUIDs(uids)
	if err != nil {
		return err
	}
	if len(uids) == 0 {
		return nil
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	return f.fetchTrainingCandidates(ctx, c, mailbox, uids, handle)
}

func (f *Fetcher) fetchTrainingCandidates(ctx context.Context, c trainingCandidateClient, mailbox string, uids []uint32, handle func(syncer.TrainingCandidate) error) error {
	if _, err := c.Select(mailbox, true); err != nil {
		return fmt.Errorf("select mailbox %q read-only for training fetch: %w", mailbox, err)
	}
	section := trainingBodySection()
	items := []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate, imap.FetchRFC822Size, imap.FetchFlags, section.FetchItem()}
	for i := 0; i < len(uids); i += f.trainingBatchSize() {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := i + f.trainingBatchSize()
		if end > len(uids) {
			end = len(uids)
		}
		requested := uids[i:end]
		seqset := new(imap.SeqSet)
		seqset.AddNum(requested...)
		messages := make(chan *imap.Message, len(requested))
		done := make(chan error, 1)
		go func() {
			done <- c.UidFetch(seqset, items, messages)
		}()
		byUID := make(map[uint32]syncer.TrainingCandidate, len(requested))
		var readErr error
		var batchErr error
		for msg := range messages {
			if msg == nil || msg.Uid == 0 {
				continue
			}
			body := msg.GetBody(section)
			if body == nil {
				continue
			}
			raw, err := io.ReadAll(io.LimitReader(body, syncer.MaxTrainingCandidateBodyBytes+1))
			if err != nil {
				if readErr == nil {
					readErr = fmt.Errorf("read training body mailbox %q UID %d: %w", mailbox, msg.Uid, err)
				}
				continue
			}
			truncated := len(raw) > syncer.MaxTrainingCandidateBodyBytes || int64(msg.Size) > syncer.MaxTrainingCandidateBodyBytes
			if len(raw) > syncer.MaxTrainingCandidateBodyBytes {
				raw = raw[:syncer.MaxTrainingCandidateBodyBytes]
			}
			if _, exists := byUID[msg.Uid]; exists {
				if batchErr == nil {
					batchErr = fmt.Errorf("IMAP server returned training UID %d more than once", msg.Uid)
				}
				continue
			}
			byUID[msg.Uid] = syncer.TrainingCandidate{
				FetchedMessage: syncer.FetchedMessage{
					Mailbox:      mailbox,
					UID:          msg.Uid,
					InternalDate: msg.InternalDate,
					Size:         int64(msg.Size),
					Flags:        append([]string(nil), msg.Flags...),
					Raw:          raw,
				},
				Truncated: truncated,
			}
		}
		if err := <-done; err != nil {
			return fmt.Errorf("fetch training bodies mailbox %q UID batch %s: %w", mailbox, describeBatch(requested), err)
		}
		if batchErr != nil {
			return batchErr
		}
		if readErr != nil {
			return readErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, uid := range requested {
			candidate, ok := byUID[uid]
			if !ok {
				return fmt.Errorf("IMAP server omitted training body mailbox %q UID %d", mailbox, uid)
			}
			if err := handle(candidate); err != nil {
				return fmt.Errorf("handle training candidate mailbox %q UID %d: %w", mailbox, uid, err)
			}
		}
	}
	return nil
}

func normalizeTrainingUIDs(uids []uint32) ([]uint32, error) {
	if len(uids) > syncer.MaxTrainingCandidateCount {
		return nil, fmt.Errorf("training candidate UID count %d exceeds maximum %d", len(uids), syncer.MaxTrainingCandidateCount)
	}
	seen := make(map[uint32]bool, len(uids))
	out := make([]uint32, 0, len(uids))
	for _, uid := range uids {
		if uid == 0 {
			return nil, errors.New("training candidate UIDs must be nonzero")
		}
		if !seen[uid] {
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out, nil
}

func (f *Fetcher) trainingBatchSize() int {
	const maxTrainingBatchSize = 20
	if f != nil && f.BatchSize > 0 && f.BatchSize < maxTrainingBatchSize {
		return int(f.BatchSize)
	}
	if f != nil && f.BatchSize >= maxTrainingBatchSize {
		return maxTrainingBatchSize
	}
	return 10
}

func trainingBodySection() *imap.BodySectionName {
	return &imap.BodySectionName{Peek: true, Partial: []int{0, syncer.MaxTrainingCandidateBodyBytes}}
}

var _ syncer.TrainingCandidateFetcher = (*Fetcher)(nil)

// MailboxStatus uses IMAP STATUS instead of SELECT where possible so folder counts
// and UIDNEXT can be refreshed cheaply for progress planning and UI hints.
func (f *Fetcher) MailboxStatus(ctx context.Context, account store.MailAccount, mailbox string) (syncer.MailboxStatus, error) {
	select {
	case <-ctx.Done():
		return syncer.MailboxStatus{}, ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return syncer.MailboxStatus{}, err
	}
	defer release()
	status, err := c.Status(mailbox, []imap.StatusItem{imap.StatusMessages, imap.StatusUnseen, imap.StatusUidNext, imap.StatusUidValidity})
	if err != nil {
		statusErr := fmt.Errorf("status mailbox %q: %w", mailbox, err)
		if mailboxMissing(err) {
			return syncer.MailboxStatus{}, syncer.MailboxGone(statusErr)
		}
		return syncer.MailboxStatus{}, statusErr
	}
	return syncer.MailboxStatus{Messages: status.Messages, Unseen: status.Unseen, UIDNext: status.UidNext, UIDValidity: status.UidValidity}, nil
}

// CreateMailbox issues IMAP CREATE for a server-side folder. Rolltop creates the
// local mailbox row only after this succeeds.
func (f *Fetcher) CreateMailbox(ctx context.Context, account store.MailAccount, mailbox string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" {
		return fmt.Errorf("folder name is required")
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if err := c.Create(mailbox); err != nil {
		return fmt.Errorf("create IMAP folder %q: %w", mailbox, err)
	}
	return nil
}

// UIDs returns every UID currently present in a mailbox for local deletion/reconciliation checks.
func (f *Fetcher) UIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := c.Select(mailbox, true); err != nil {
		return nil, fmt.Errorf("select mailbox %q read-only for UID reconcile: %w", mailbox, err)
	}
	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(1, 0)
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, fmt.Errorf("search UIDs in mailbox %q: %w", mailbox, err)
	}
	return uids, nil
}

// limitToSyncStart drops messages delivered before the account's configured
// start date from a search. Applying it at the server means a mailbox with
// twenty years of history never sends the bodies at all, which is the whole
// point: the alternative is downloading everything and discarding it here.
//
// SINCE compares INTERNALDATE at day granularity, so the boundary day is
// included whole. Erring towards one extra day beats silently dropping mail
// that arrived on the chosen date.
//
// This belongs only on searches that decide what to download. The searches that
// decide what to delete or how to set flags must keep seeing the whole mailbox:
// reconciliation removes local messages missing from the server's UID list, and
// UpdateMailboxReadFlags marks every local message not in the seen list as
// unread. Handing either a cutoff-limited list would delete or unread the mail
// that was mirrored before the cutoff was set. Repair gets its own limited list
// through MailboxUIDSnapshot.FetchableUIDs instead.
func limitToSyncStart(criteria *imap.SearchCriteria, account store.MailAccount) *imap.SearchCriteria {
	if account.SyncStartAt.IsZero() {
		return criteria
	}
	criteria.Since = account.SyncStartAt
	return criteria
}

// FetchMailbox is the incremental body fetch path. It selects read-only, searches
// for UIDs greater than afterUID, fetches RFC822 bodies in batches, and streams each
// result to the syncer callback instead of accumulating a mailbox in memory.
func (f *Fetcher) FetchMailbox(ctx context.Context, account store.MailAccount, mailbox string, afterUID uint32, handle func(syncer.FetchedMessage) error) error {
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()

	mbox, err := c.Select(mailbox, true)
	if err != nil {
		return fmt.Errorf("select mailbox %q read-only: %w", mailbox, err)
	}
	if mbox.Messages == 0 || mbox.UidNext <= afterUID+1 || afterUID == ^uint32(0) {
		return nil
	}

	criteria := imap.NewSearchCriteria()
	criteria.Uid = new(imap.SeqSet)
	criteria.Uid.AddRange(afterUID+1, 0)
	uids, err := c.UidSearch(limitToSyncStart(criteria, account))
	if err != nil {
		return fmt.Errorf("search new UIDs in mailbox %q after UID %d: %w", mailbox, afterUID, err)
	}
	return f.fetchUIDs(ctx, c, mailbox, uids, handle)
}

// FetchUIDs fetches a known sparse UID set. Explicit folder repair uses this to
// fill local holes without downloading every already-mirrored message body.
//
// A requested UID the server returns nothing for is skipped (and logged), not
// treated as a failure: within one selected mailbox it has been expunged since
// the set was chosen, which is the common reason a repair hole exists and cannot
// be filled. Failing the whole batch on it — the pre-vanished-skip behaviour —
// would abort filling every other hole in the set the moment one message was
// gone. A UID that is only transiently withheld (a non-conforming server, not an
// expunge) leaves the mailbox short of its remote count, so the caller's own
// completeness check re-runs the repair rather than the hole persisting unseen.
func (f *Fetcher) FetchUIDs(ctx context.Context, account store.MailAccount, mailbox string, uids []uint32, handle func(syncer.FetchedMessage) error) error {
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if _, err := c.Select(mailbox, true); err != nil {
		return fmt.Errorf("select mailbox %q read-only: %w", mailbox, err)
	}
	return f.fetchUIDs(ctx, c, mailbox, uids, handle)
}

// fetchUIDs downloads bodies in batches that respect both a message count and a
// byte budget. The whole batch stays in memory until its last message has been
// stored, deliberately: handing messages over while the UID FETCH is still open
// would put storage, MIME parsing, and Bleve commits back inside the IMAP
// command deadline. Planning the batch in bytes is what keeps that decision
// affordable, so a folder with large attachments no longer decides how much
// memory a sync turn needs.
func (f *Fetcher) fetchUIDs(ctx context.Context, c *client.Client, mailbox string, uids []uint32, handle func(syncer.FetchedMessage) error) error {
	uids = normalizeUIDList(uids)
	if len(uids) == 0 {
		return nil
	}
	if handle == nil {
		return errors.New("fetch UIDs requires a message handler")
	}
	batchSize := f.batchSize()
	section := rawBodySection()
	items := []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate, imap.FetchRFC822Size, imap.FetchFlags, section.FetchItem()}
	probeUnavailable := false
	for _, window := range uidProbeWindows(uids) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		var sizes map[uint32]int64
		if !probeUnavailable {
			probed, err := probeUIDSizes(ctx, c, mailbox, window)
			switch {
			case err == nil:
				sizes = probed
			case ctx.Err() != nil:
				return err
			default:
				// A server that will not answer a metadata probe still gets its
				// bodies. Planning by message count is what this fetcher did
				// before it planned by bytes, so the fetch continues rather than
				// failing the whole folder over a command the sync only wanted in
				// order to size its batches.
				probeUnavailable = true
				log.Printf("fetch mailbox %q plans batches by message count: %v", mailbox, err)
			}
		}
		window = withoutOversized(mailbox, window, sizes)
		for _, requested := range planUIDFetchBatches(window, sizes, batchSize, f.batchBytes()) {
			if err := f.fetchUIDBatch(ctx, c, mailbox, requested, section, items, handle); err != nil {
				return err
			}
		}
	}
	return nil
}

func (f *Fetcher) batchSize() int {
	if f != nil && f.BatchSize > 0 {
		return int(f.BatchSize)
	}
	return defaultFetchBatchSize
}

func (f *Fetcher) batchBytes() int64 {
	if f != nil && f.BatchBytes > 0 {
		return f.BatchBytes
	}
	return defaultFetchBatchBytes
}

// uidProbeWindows splits a UID list into the spans one size probe covers, by UID
// count and by the length of the command that carries them.
func uidProbeWindows(uids []uint32) [][]uint32 {
	windows := make([][]uint32, 0, (len(uids)+uidSizeProbeWindow-1)/uidSizeProbeWindow)
	for start := 0; start < len(uids); {
		end := min(start+uidSizeProbeWindow, len(uids))
		for end-start > 1 && encodedUIDSetBytes(uids[start:end]) > maxUIDProbeCommandBytes {
			end = start + (end-start)/2
		}
		windows = append(windows, uids[start:end])
		start = end
	}
	return windows
}

// encodedUIDSetBytes measures the set as the server will receive it, so ranges
// are counted as ranges rather than as the UIDs they stand for.
func encodedUIDSetBytes(uids []uint32) int {
	seqset := new(imap.SeqSet)
	seqset.AddNum(uids...)
	return len(seqset.String())
}

// probeUIDSizes reads RFC822.SIZE for one window. The size of a message arrives
// with the body it is supposed to bound, so the only way to plan a body fetch by
// bytes is to ask for the sizes first; the answer is a few dozen bytes per
// message. A single message is asked about too, because one above the literal
// limit must not be requested at all. A server that omits a size leaves that
// message out of the map and gets the count-based batching this fetcher has
// always used.
func probeUIDSizes(ctx context.Context, c *client.Client, mailbox string, uids []uint32) (map[uint32]int64, error) {
	seqset := new(imap.SeqSet)
	seqset.AddNum(uids...)
	messages := make(chan *imap.Message, 64)
	done := make(chan error, 1)
	go func() {
		done <- guardedUIDFetch(ctx, c, seqset, []imap.FetchItem{imap.FetchUid, imap.FetchRFC822Size}, messages)
	}()
	sizes := make(map[uint32]int64, len(uids))
	for msg := range messages {
		if msg == nil || msg.Uid == 0 || msg.Size == 0 {
			continue
		}
		sizes[msg.Uid] = int64(msg.Size)
	}
	if err := <-done; err != nil {
		return nil, fmt.Errorf("fetch mailbox %q UID size batch %s: %w", mailbox, describeBatch(uids), err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return sizes, nil
}

// withoutOversized leaves out the messages no connection here would take. Asking
// for one ends the connection, and with it every poll of the folder that holds it.
func withoutOversized(mailbox string, uids []uint32, sizes map[uint32]int64) []uint32 {
	kept := make([]uint32, 0, len(uids))
	for _, uid := range uids {
		if sizes[uid] > maxIMAPLiteralBytes {
			log.Printf("fetch mailbox %q leaves out UID %d: %d bytes is above the limit of %d", mailbox, uid, sizes[uid], maxIMAPLiteralBytes)
			continue
		}
		kept = append(kept, uid)
	}
	return kept
}

// planUIDFetchBatches groups UIDs into batches that stay inside both budgets. A
// message larger than the byte budget on its own still gets fetched, in a batch
// of its own: it cannot be made smaller, but it must not arrive alongside
// anything else.
func planUIDFetchBatches(uids []uint32, sizes map[uint32]int64, maxMessages int, maxBytes int64) [][]uint32 {
	if len(uids) == 0 {
		return nil
	}
	if maxMessages < 1 {
		maxMessages = 1
	}
	batches := make([][]uint32, 0, (len(uids)+maxMessages-1)/maxMessages)
	start := 0
	batchBytes := int64(0)
	for i, uid := range uids {
		size := int64(assumedMessageBytes)
		if known, ok := sizes[uid]; ok && known > 0 {
			size = known
		}
		if i > start && (i-start >= maxMessages || (maxBytes > 0 && batchBytes+size > maxBytes)) {
			batches = append(batches, uids[start:i])
			start = i
			batchBytes = 0
		}
		batchBytes += size
	}
	return append(batches, uids[start:])
}

func (f *Fetcher) fetchUIDBatch(ctx context.Context, c *client.Client, mailbox string, requested []uint32,
	section *imap.BodySectionName, items []imap.FetchItem, handle func(syncer.FetchedMessage) error,
) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	seqset := new(imap.SeqSet)
	seqset.AddNum(requested...)
	// The buffer never needs to outgrow the batch, and sizing it to the batch is
	// what makes the byte budget a real bound: a larger buffer would let the
	// server queue bodies from beyond the batch that was planned.
	messages := make(chan *imap.Message, min(len(requested), 20))
	done := make(chan error, 1)
	go func() {
		done <- guardedUIDFetch(ctx, c, seqset, items, messages)
	}()
	fetched := make([]syncer.FetchedMessage, 0, len(requested))
	var readErr error
	for msg := range messages {
		if msg == nil {
			continue
		}
		body := msg.GetBody(section)
		if body == nil {
			continue
		}
		raw, err := io.ReadAll(body)
		if err != nil {
			if readErr == nil {
				readErr = fmt.Errorf("read message body mailbox %q UID %d: %w", mailbox, msg.Uid, err)
			}
			continue
		}
		fetched = append(fetched, syncer.FetchedMessage{
			Mailbox:      mailbox,
			UID:          msg.Uid,
			InternalDate: msg.InternalDate,
			Size:         int64(msg.Size),
			Flags:        msg.Flags,
			Raw:          raw,
		})
	}
	if err := <-done; err != nil {
		return fmt.Errorf("fetch mailbox %q UID batch %s: %w", mailbox, describeBatch(requested), err)
	}
	if readErr != nil {
		return readErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	ordered, missing, err := orderFetchedUIDBatch(requested, fetched)
	if err != nil {
		return fmt.Errorf("fetch mailbox %q UID batch %s: %w", mailbox, describeBatch(requested), err)
	}
	if len(missing) > 0 {
		// The server returned no data for these UIDs. A concurrent expunge (this
		// account on another client, or a rule firing on the server) between the
		// UID set being chosen and this FETCH is exactly what that looks like, and
		// it is routine — a UID FETCH is defined to return nothing for a UID that
		// no longer exists. Failing the batch here dropped the whole folder into
		// account backoff over mail that is simply gone; skipping the vanished
		// UIDs lets the turn finish with the messages that are still there.
		log.Printf("fetch mailbox %q skipped %d vanished UID(s) %s", mailbox, len(missing), describeBatch(missing))
	}
	fetched = nil
	for i := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := handle(ordered[i]); err != nil {
			return fmt.Errorf("store message mailbox %q UID %d: %w", mailbox, ordered[i].UID, err)
		}
		// Drop each body as soon as it is stored. Holding the whole batch until
		// the last message has been parsed and indexed keeps the largest mails in
		// the folder resident for the entire batch.
		ordered[i].Raw = nil
	}
	return nil
}

// guardedUIDFetch prevents go-imap's absolute command deadline from remaining
// armed while fetched messages are parsed, stored, and indexed. The dependency
// has no context-aware command API, so cancellation closes the connection to
// unblock an active fetch.
//
// The command is bounded by progress, not by a flat wall clock: the watchdog
// terminates the connection only when no byte has arrived for a whole idle
// window. A flat per-command deadline over a multi-megabyte batch failed any
// link slower than batch-size/deadline — deterministically, on every retry —
// while a genuinely dead connection still waited out the full deadline. A
// client whose socket is not activity-tracked (tests, exotic constructions)
// keeps the historical absolute deadline.
func guardedUIDFetch(ctx context.Context, c *client.Client, seqset *imap.SeqSet, items []imap.FetchItem, messages chan *imap.Message) error {
	if err := ctx.Err(); err != nil {
		close(messages)
		return err
	}
	if c == nil {
		close(messages)
		return errors.New("fetch UIDs requires an IMAP client")
	}

	previousTimeout := c.Timeout
	c.Timeout = 0
	defer func() { c.Timeout = previousTimeout }()

	idleTimeout := previousTimeout
	if idleTimeout <= 0 {
		idleTimeout = defaultIMAPCommandTimeout
	}

	terminated := make(chan struct{})
	stopTerminate := context.AfterFunc(ctx, func() {
		terminateClient(c)
		close(terminated)
	})

	stalled := make(chan struct{})
	watchStop := make(chan struct{})
	if tracked, ok := connActivityRegistry.Load(c); ok {
		activity := tracked.(*connActivity)
		activity.touch()
		tick := idleTimeout / 4
		if tick > time.Second {
			tick = time.Second
		}
		if tick < 10*time.Millisecond {
			tick = 10 * time.Millisecond
		}
		go func() {
			ticker := time.NewTicker(tick)
			defer ticker.Stop()
			for {
				select {
				case <-watchStop:
					return
				case <-ticker.C:
					if activity.idleFor() < idleTimeout {
						continue
					}
					close(stalled)
					terminateClient(c)
					return
				}
			}
		}()
	} else {
		fallback := time.AfterFunc(idleTimeout, func() {
			close(stalled)
			terminateClient(c)
		})
		defer fallback.Stop()
	}

	err := c.UidFetch(seqset, items, messages)
	close(watchStop)
	if !stopTerminate() {
		<-terminated
	}
	select {
	case <-stalled:
		return fmt.Errorf("%w: no data for %s from the server", errFetchStalled, idleTimeout)
	default:
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return err
}

// orderFetchedUIDBatch reorders the server's response to match the requested
// order and reports which requested UIDs the server returned nothing for. A
// missing UID is not an error: within one selected mailbox UIDVALIDITY is fixed,
// so a UID a UID FETCH omits has been expunged since the set was chosen, and the
// batch's own comment explains why the caller skips it rather than failing the
// turn. Only a genuinely malformed response — the same UID returned twice — is
// an error.
func orderFetchedUIDBatch(requested []uint32, fetched []syncer.FetchedMessage) ([]syncer.FetchedMessage, []uint32, error) {
	wanted := make(map[uint32]bool, len(requested))
	for _, uid := range requested {
		if uid != 0 {
			wanted[uid] = true
		}
	}
	byUID := make(map[uint32]syncer.FetchedMessage, len(fetched))
	for _, message := range fetched {
		if !wanted[message.UID] {
			continue
		}
		if _, exists := byUID[message.UID]; exists {
			return nil, nil, fmt.Errorf("IMAP server returned UID %d more than once", message.UID)
		}
		byUID[message.UID] = message
	}
	ordered := make([]syncer.FetchedMessage, 0, len(requested))
	var missing []uint32
	for _, uid := range requested {
		message, ok := byUID[uid]
		if !ok {
			missing = append(missing, uid)
			continue
		}
		ordered = append(ordered, message)
	}
	return ordered, missing, nil
}

func normalizeUIDList(uids []uint32) []uint32 {
	if len(uids) == 0 {
		return nil
	}
	out := append([]uint32(nil), uids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 0
	var prev uint32
	for _, uid := range out {
		if uid == 0 || (n > 0 && uid == prev) {
			continue
		}
		out[n] = uid
		n++
		prev = uid
	}
	return out[:n]
}

// FetchMessage retrieves one raw message body for on-demand thread hydration or
// attachment download when the local blob has been pruned.
func (f *Fetcher) FetchMessage(ctx context.Context, account store.MailAccount, mailbox string, uid uint32) (syncer.FetchedMessage, error) {
	select {
	case <-ctx.Done():
		return syncer.FetchedMessage{}, ctx.Err()
	default:
	}
	if uid == 0 {
		return syncer.FetchedMessage{}, fmt.Errorf("fetch message requires a nonzero UID")
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return syncer.FetchedMessage{}, err
	}
	releaseOwned := true
	defer func() {
		if releaseOwned {
			release()
		}
	}()
	selected, err := c.Select(mailbox, true)
	if err != nil {
		return syncer.FetchedMessage{}, fmt.Errorf("select mailbox %q read-only: %w", mailbox, err)
	}
	if selected == nil || selected.UidValidity == 0 {
		return syncer.FetchedMessage{}, fmt.Errorf("select mailbox %q returned no UIDVALIDITY", mailbox)
	}
	section := rawBodySection()
	items := []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate, imap.FetchRFC822Size, imap.FetchFlags, section.FetchItem()}
	seqset := new(imap.SeqSet)
	seqset.AddNum(uid)
	messages := make(chan *imap.Message, 1)
	done := make(chan error, 1)
	go func() {
		// A single hydrated message can be arbitrarily large, so it gets the
		// same progress-bounded watchdog as batch fetches: the flat command
		// deadline could never deliver a body bigger than the link's share of it.
		done <- guardedUIDFetch(ctx, c, seqset, items, messages)
	}()
	var out syncer.FetchedMessage
	found := false
	for msg := range messages {
		if ctx.Err() != nil {
			// Abandon the read but keep the fetch goroutine unblocked: drain the
			// channel and release the client in the background so the connection
			// is only returned to the pool once the command has finished.
			releaseOwned = false
			drainAndRelease(messages, done, release)
			return syncer.FetchedMessage{}, ctx.Err()
		}
		if msg == nil || msg.Uid != uid {
			continue
		}
		body := msg.GetBody(section)
		if body == nil {
			continue
		}
		raw, err := io.ReadAll(body)
		if err != nil {
			releaseOwned = false
			drainAndRelease(messages, done, release)
			return syncer.FetchedMessage{}, fmt.Errorf("read message body mailbox %q UID %d: %w", mailbox, uid, err)
		}
		out = syncer.FetchedMessage{
			Mailbox:      mailbox,
			UID:          msg.Uid,
			UIDValidity:  selected.UidValidity,
			InternalDate: msg.InternalDate,
			Size:         int64(msg.Size),
			Flags:        msg.Flags,
			Raw:          raw,
		}
		found = true
	}
	if err := <-done; err != nil {
		return syncer.FetchedMessage{}, fmt.Errorf("fetch mailbox %q UID %d: %w", mailbox, uid, err)
	}
	if !found {
		return syncer.FetchedMessage{}, fmt.Errorf("message not found mailbox %q UID %d", mailbox, uid)
	}
	return out, nil
}

// rawBodySection fetches message data without implicitly setting the IMAP
// \Seen flag. Rolltop changes remote read state only through its explicit
// read-state synchronization path.
func rawBodySection() *imap.BodySectionName {
	return &imap.BodySectionName{Peek: true}
}

// AppendMessage copies an already-sent RFC822 message into a remote mailbox and
// returns the server-assigned UID plus canonical raw body. UIDPLUS APPENDUID is
// authoritative; older servers are correlated by comparing the fetched RFC822
// bytes rather than trusting Message-ID or UIDNEXT alone.
func (f *Fetcher) AppendMessage(ctx context.Context, account store.MailAccount, mailbox string, raw []byte, messageID string, date time.Time) (syncer.FetchedMessage, error) {
	return f.AppendMessageWithFlags(ctx, account, mailbox, raw, messageID, date, []string{imap.SeenFlag})
}

// AppendMessageWithFlags copies an RFC822 payload into a remote mailbox with
// caller-provided IMAP flags. Draft saves use \Draft while sent-message copies
// keep the existing \Seen behavior.
func (f *Fetcher) AppendMessageWithFlags(ctx context.Context, account store.MailAccount, mailbox string, raw []byte, messageID string, date time.Time, flags []string) (syncer.FetchedMessage, error) {
	select {
	case <-ctx.Done():
		return syncer.FetchedMessage{}, ctx.Err()
	default:
	}
	mailbox = strings.TrimSpace(mailbox)
	if mailbox == "" || len(raw) == 0 {
		return syncer.FetchedMessage{}, fmt.Errorf("append message requires a mailbox and raw message")
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return syncer.FetchedMessage{}, err
	}
	defer release()

	var beforeUIDNext, beforeUIDValidity uint32
	if status, err := c.Status(mailbox, []imap.StatusItem{imap.StatusUidNext, imap.StatusUidValidity}); err == nil && status != nil {
		beforeUIDNext = status.UidNext
		beforeUIDValidity = status.UidValidity
	}
	stopWaiting := watchLiteralWait(c)
	receipt, err := executeAppend(c, mailbox, flags, date, bytes.NewReader(raw))
	stopWaiting()
	if err != nil {
		return syncer.FetchedMessage{}, fmt.Errorf("append message to mailbox %q: %w", mailbox, err)
	}
	mbox, err := c.Select(mailbox, true)
	if err != nil {
		return syncer.FetchedMessage{}, syncer.AppendApplied(fmt.Errorf("select mailbox %q after append: %w", mailbox, err))
	}
	if receipt != nil {
		if mbox == nil || mbox.UidValidity == 0 || mbox.UidValidity != receipt.UIDValidity {
			selectedUIDValidity := uint32(0)
			if mbox != nil {
				selectedUIDValidity = mbox.UidValidity
			}
			return syncer.FetchedMessage{}, syncer.AppendApplied(fmt.Errorf(
				"append mailbox %q returned APPENDUID validity %d, selected validity %d",
				mailbox, receipt.UIDValidity, selectedUIDValidity))
		}
		fetched, fetchErr := f.fetchOneUID(ctx, c, mailbox, receipt.UID)
		if fetchErr != nil {
			return syncer.FetchedMessage{}, syncer.AppendApplied(fetchErr)
		}
		fetched.UIDValidity = receipt.UIDValidity
		fetched.AppendUIDAuthoritative = true
		return fetched, nil
	}
	if mbox != nil && beforeUIDValidity > 0 && mbox.UidValidity > 0 && beforeUIDValidity != mbox.UidValidity {
		return syncer.FetchedMessage{}, syncer.AppendApplied(fmt.Errorf(
			"mailbox %q UIDVALIDITY changed from %d to %d while confirming append",
			mailbox, beforeUIDValidity, mbox.UidValidity))
	}
	if id := strings.TrimSpace(messageID); id != "" && beforeUIDNext > 0 {
		criteria := imap.NewSearchCriteria()
		criteria.Header.Set("Message-ID", id)
		uids, err := c.UidSearch(criteria)
		if err == nil && len(uids) > 0 {
			postUIDNext := uint32(0)
			if mbox != nil {
				postUIDNext = mbox.UidNext
			}
			uids = appendCandidateUIDs(uids, beforeUIDNext, postUIDNext)
			fetched, matched, fetchErr := f.fetchMatchingAppendCandidate(ctx, c, mailbox, uids, raw)
			if fetchErr != nil {
				return syncer.FetchedMessage{}, syncer.AppendApplied(fetchErr)
			}
			if matched && mbox != nil {
				fetched.UIDValidity = mbox.UidValidity
			}
			if matched {
				return fetched, nil
			}
		}
	}
	postUIDNext := uint32(0)
	if mbox != nil {
		postUIDNext = mbox.UidNext
	}
	if candidateUID, ok := appendUIDNextCandidate(beforeUIDNext, postUIDNext); ok {
		fetched, fetchErr := f.fetchOneUID(ctx, c, mailbox, candidateUID)
		if fetchErr != nil {
			return syncer.FetchedMessage{}, syncer.AppendApplied(fetchErr)
		}
		if appendRawMatches(raw, fetched.Raw) {
			fetched.UIDValidity = mbox.UidValidity
			return fetched, nil
		}
	}
	return syncer.FetchedMessage{}, syncer.AppendApplied(fmt.Errorf("sent message was appended to mailbox %q, but its UID could not be confirmed", mailbox))
}

type appendExecutor interface {
	Execute(imap.Commander, responses.Handler) (*imap.StatusResp, error)
}

const appendUIDResponseCode imap.StatusRespCode = "APPENDUID"

type appendReceipt struct {
	UIDValidity uint32
	UID         uint32
}

// executeAppend preserves the distinction the high-level client.Append API
// drops: a tagged NO/BAD is definitive, while a transport failure before the
// tagged response leaves the remote outcome unknown. A successful UIDPLUS
// response also carries the exact destination mailbox generation and UID.
func executeAppend(c appendExecutor, mailbox string, flags []string, date time.Time, message imap.Literal) (*appendReceipt, error) {
	status, err := c.Execute(&commands.Append{
		Mailbox: mailbox,
		Flags:   flags,
		Date:    date,
		Message: message,
	}, nil)
	if err != nil {
		return nil, syncer.AppendOutcomeUnknown(err)
	}
	if status == nil {
		return nil, syncer.AppendOutcomeUnknown(errors.New("IMAP connection closed before APPEND completed"))
	}
	if err := status.Err(); err != nil {
		return nil, err
	}
	return parseAppendReceipt(status), nil
}

func parseAppendReceipt(status *imap.StatusResp) *appendReceipt {
	if status == nil || !strings.EqualFold(string(status.Code), string(appendUIDResponseCode)) || len(status.Arguments) != 2 {
		return nil
	}
	uidValidityValue, ok := responseAtom(status.Arguments[0])
	if !ok {
		return nil
	}
	uidValidity, err := strconv.ParseUint(uidValidityValue, 10, 32)
	if err != nil || uidValidity == 0 {
		return nil
	}
	uidValue, ok := responseAtom(status.Arguments[1])
	if !ok {
		return nil
	}
	uid, ok := singleStaticUID(uidValue)
	if !ok {
		return nil
	}
	return &appendReceipt{UIDValidity: uint32(uidValidity), UID: uid}
}

// Only UIDs allocated between the pre-APPEND STATUS and post-APPEND SELECT can
// belong to this operation. Without both bounds, Message-ID matches may be old.
func appendCandidateUIDs(uids []uint32, beforeUIDNext, afterUIDNext uint32) []uint32 {
	if beforeUIDNext == 0 || afterUIDNext <= beforeUIDNext {
		return nil
	}
	out := make([]uint32, 0, len(uids))
	for _, uid := range uids {
		if uid >= beforeUIDNext && uid < afterUIDNext {
			out = append(out, uid)
		}
	}
	return out
}

func appendUIDNextCandidate(beforeUIDNext, afterUIDNext uint32) (uint32, bool) {
	if beforeUIDNext == 0 || afterUIDNext <= beforeUIDNext || afterUIDNext <= 1 {
		return 0, false
	}
	return afterUIDNext - 1, true
}

func (f *Fetcher) fetchMatchingAppendCandidate(ctx context.Context, c *client.Client, mailbox string, uids []uint32, raw []byte) (syncer.FetchedMessage, bool, error) {
	if len(uids) == 0 {
		return syncer.FetchedMessage{}, false, nil
	}
	candidates := make([]syncer.FetchedMessage, 0, len(uids))
	if err := f.fetchUIDs(ctx, c, mailbox, uids, func(message syncer.FetchedMessage) error {
		candidates = append(candidates, message)
		return nil
	}); err != nil {
		return syncer.FetchedMessage{}, false, err
	}
	matched, ok := matchAppendedMessage(raw, candidates)
	return matched, ok, nil
}

func matchAppendedMessage(raw []byte, candidates []syncer.FetchedMessage) (syncer.FetchedMessage, bool) {
	var matched syncer.FetchedMessage
	found := false
	for _, candidate := range candidates {
		if !appendRawMatches(raw, candidate.Raw) {
			continue
		}
		if !found || candidate.UID > matched.UID {
			matched = candidate
			found = true
		}
	}
	return matched, found
}

func appendRawMatches(appended, fetched []byte) bool {
	return bytes.Equal(appended, fetched) || store.CanonicalMessageSHA256(appended) == store.CanonicalMessageSHA256(fetched)
}

func (f *Fetcher) fetchOneUID(ctx context.Context, c *client.Client, mailbox string, uid uint32) (syncer.FetchedMessage, error) {
	var out syncer.FetchedMessage
	found := false
	err := f.fetchUIDs(ctx, c, mailbox, []uint32{uid}, func(msg syncer.FetchedMessage) error {
		out = msg
		found = true
		return nil
	})
	if err != nil {
		return syncer.FetchedMessage{}, err
	}
	if !found {
		return syncer.FetchedMessage{}, fmt.Errorf("message not found mailbox %q UID %d after append", mailbox, uid)
	}
	return out, nil
}

// SetSeen is the one remote read-state mutation Rolltop intentionally allows:
// it toggles only the IMAP \Seen flag for a single UID.
func (f *Fetcher) SetSeen(ctx context.Context, account store.MailAccount, mailbox string, uid uint32, seen bool) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if _, err := c.Select(mailbox, false); err != nil {
		return fmt.Errorf("select mailbox %q read-write: %w", mailbox, err)
	}
	seqset := new(imap.SeqSet)
	seqset.AddNum(uid)
	var op imap.FlagsOp = imap.AddFlags
	if !seen {
		op = imap.RemoveFlags
	}
	item := imap.FormatFlagsOp(op, true)
	if err := c.UidStore(seqset, item, []interface{}{imap.SeenFlag}, nil); err != nil {
		return fmt.Errorf("sync seen flag mailbox %q UID %d: %w", mailbox, uid, err)
	}
	return nil
}

// SeenUIDs returns the remote set of read messages so local read state can be
// reconciled after another client changes flags.
func (f *Fetcher) SeenUIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := c.Select(mailbox, true); err != nil {
		return nil, fmt.Errorf("select mailbox %q read-only for seen search: %w", mailbox, err)
	}
	criteria := imap.NewSearchCriteria()
	criteria.WithFlags = []string{imap.SeenFlag}
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, fmt.Errorf("search seen UIDs in mailbox %q: %w", mailbox, err)
	}
	return uids, nil
}

// SetFlagged toggles the IMAP \Flagged flag for one UID so local star changes can be pushed upstream.
func (f *Fetcher) SetFlagged(ctx context.Context, account store.MailAccount, mailbox string, uid uint32, flagged bool) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if _, err := c.Select(mailbox, false); err != nil {
		return fmt.Errorf("select mailbox %q read-write: %w", mailbox, err)
	}
	seqset := new(imap.SeqSet)
	seqset.AddNum(uid)
	var op imap.FlagsOp = imap.AddFlags
	if !flagged {
		op = imap.RemoveFlags
	}
	item := imap.FormatFlagsOp(op, true)
	if err := c.UidStore(seqset, item, []interface{}{imap.FlaggedFlag}, nil); err != nil {
		return fmt.Errorf("sync flagged flag mailbox %q UID %d: %w", mailbox, uid, err)
	}
	return nil
}

// FlaggedUIDs returns the remote starred set. The syncer stores this locally so
// Rolltop reflects stars added by another IMAP client.
func (f *Fetcher) FlaggedUIDs(ctx context.Context, account store.MailAccount, mailbox string) ([]uint32, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return nil, err
	}
	defer release()
	if _, err := c.Select(mailbox, true); err != nil {
		return nil, fmt.Errorf("select mailbox %q read-only for flagged search: %w", mailbox, err)
	}
	criteria := imap.NewSearchCriteria()
	criteria.WithFlags = []string{imap.FlaggedFlag}
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, fmt.Errorf("search flagged UIDs in mailbox %q: %w", mailbox, err)
	}
	return uids, nil
}

// MoveMessage uses IMAP MOVE for one UID and refuses to emulate move with copy/delete when the server lacks support.
func (f *Fetcher) MoveMessage(ctx context.Context, account store.MailAccount, sourceMailbox string, destMailbox string, uid uint32) error {
	return errors.New("generation-safe IMAP move requires an expected source UIDVALIDITY")
}

// WatchMailbox keeps an IMAP IDLE session open for one folder and invokes onChange
// when the server reports message/mailbox updates. The runner decides what to sync.
func (f *Fetcher) WatchMailbox(ctx context.Context, account store.MailAccount, mailbox string, onChange func()) error {
	if strings.TrimSpace(mailbox) == "" {
		return fmt.Errorf("watch mailbox requires a mailbox name")
	}
	c, release, err := f.sessionClient(ctx, account)
	if err != nil {
		return err
	}
	defer release()
	if _, err := c.Select(mailbox, true); err != nil {
		return fmt.Errorf("select mailbox %q read-only for IDLE: %w", mailbox, err)
	}
	// IDLE is intentionally long-lived and has its own context/stop handling.
	// Restore the normal timeout before any final non-IDLE command handling.
	c.Timeout = 0
	defer func() { c.Timeout = f.commandTimeout() }()
	log.Printf("imap idle account_id=%d mailbox=%s: selected read-only", account.ID, mailbox)
	updates := make(chan client.Update, 10)
	c.Updates = updates
	for {
		if err := f.idleMailboxOnce(ctx, c, updates, mailbox, onChange); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

// idleMailboxOnce runs one bounded IDLE cycle. It exits on update, timeout, or
// context cancellation so callers can restart cleanly without a stuck connection.
func (f *Fetcher) idleMailboxOnce(ctx context.Context, c *client.Client, updates <-chan client.Update, mailbox string, onChange func()) error {
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- c.Idle(stop, &client.IdleOptions{LogoutTimeout: -1})
	}()
	stopIdle := func() {
		_ = stopIdleSession(stop, done, c.Terminate, idleStopGrace)
	}
	timer := time.NewTimer(idleCycleDuration)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			stopIdle()
			return ctx.Err()
		case err := <-done:
			if err != nil {
				return fmt.Errorf("IDLE mailbox %q: %w", mailbox, err)
			}
			return nil
		case update, ok := <-updates:
			if !ok {
				if err := stopIdleSession(stop, done, c.Terminate, idleStopGrace); err != nil {
					return fmt.Errorf("IDLE mailbox %q: %w", mailbox, err)
				}
				return fmt.Errorf("IDLE mailbox %q updates channel closed", mailbox)
			}
			switch update.(type) {
			case *client.MailboxUpdate, *client.MessageUpdate, *client.ExpungeUpdate:
				if onChange != nil {
					onChange()
				}
			}
			if err := stopIdleSession(stop, done, c.Terminate, idleStopGrace); err != nil {
				return fmt.Errorf("IDLE mailbox %q: %w", mailbox, err)
			}
			return nil
		case <-timer.C:
			if err := stopIdleSession(stop, done, c.Terminate, idleStopGrace); err != nil {
				return fmt.Errorf("IDLE mailbox %q: %w", mailbox, err)
			}
			return nil
		}
	}
}

func stopIdleSession(stop chan struct{}, done <-chan error, terminate func() error, grace time.Duration) error {
	close(stop)
	if grace <= 0 {
		grace = idleStopGrace
	}
	timer := time.NewTimer(grace)
	select {
	case err := <-done:
		timer.Stop()
		return err
	case <-timer.C:
	}
	if terminate != nil {
		if err := terminate(); err != nil {
			return fmt.Errorf("%w: terminate connection: %v", errIdleStopTimeout, err)
		}
	}
	timer = time.NewTimer(grace)
	defer timer.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("%w: %v", errIdleStopTimeout, err)
		}
		return errIdleStopTimeout
	case <-timer.C:
		return errIdleStopTimeout
	}
}

// login authenticates an account with whichever credential it is configured
// for. Both paths obtain the secret at the last possible moment: a password is
// decrypted here, and an access token is minted here, so neither sits in memory
// while a connection is merely being considered.
func (f *Fetcher) login(account store.MailAccount) (*client.Client, error) {
	if account.UsesGoogleOAuth() {
		return f.loginWithGoogleToken(account)
	}
	password, err := mmcrypto.DecryptString(f.MasterKey, account.EncryptedPassword)
	if err != nil {
		return nil, fmt.Errorf("decrypt IMAP password: %w", err)
	}
	return f.connectAndAuthenticate(account, func(c *client.Client, _ bool) error {
		// A name or password with letters beyond ASCII is sent as a literal, and
		// waits for the server's go-ahead like an upload does.
		defer watchLiteralWait(c)()
		return c.Login(account.Username, password)
	})
}

// loginWithGoogleToken authenticates with a Google access token, letting the
// shared helper own the refresh-and-retry policy the SMTP path uses too.
func (f *Fetcher) loginWithGoogleToken(account store.MailAccount) (*client.Client, error) {
	// login has no context of its own and runs inside a goroutine that
	// loginByContext abandons on cancellation, so the token work is bounded by
	// the same command timeout the connection uses.
	ctx, cancel := context.WithTimeout(context.Background(), f.commandTimeout())
	defer cancel()
	var authenticated *client.Client
	err := googletoken.WithFreshToken(ctx, f.Tokens, account.UserID, account.GoogleConnectionID,
		func(token string) error {
			c, err := f.connectAndAuthenticate(account, authenticateXOAUTH2(account, token))
			if err != nil {
				return err
			}
			authenticated = c
			return nil
		})
	if err != nil {
		return nil, err
	}
	return authenticated, nil
}

func authenticateXOAUTH2(account store.MailAccount, token string) func(*client.Client, bool) error {
	return func(c *client.Client, encrypted bool) error {
		// Mirror the SMTP side: an access token is as good as the password it
		// replaced, so it must never go out over an unencrypted connection. The
		// SASL Start callback the go-imap client uses carries no transport
		// information, so the gate lives here, on the real connection state
		// rather than the configured intent. The state comes from the socket
		// this connection was dialed on: the client's own IsTLS only knows
		// about handshakes the library performed itself, and this one dials
		// its own socket so it can wrap it for the watchdog.
		if err := xoauth2.EnsureEncrypted(account.Host, encrypted); err != nil {
			return err
		}
		supported, err := c.SupportAuth(xoauth2.Mechanism)
		if err != nil {
			return err
		}
		if !supported {
			return fmt.Errorf("%w for %s", xoauth2.ErrUnsupported, account.Host)
		}
		return c.Authenticate(xoauth2.NewSASLClient(account.Username, token))
	}
}

// connectAndAuthenticate dials the account's server and hands the connection to
// authenticate, together with whether the transport is actually encrypted, so a
// credential that must not travel in the clear can refuse before it is sent.
func (f *Fetcher) connectAndAuthenticate(account store.MailAccount, authenticate func(c *client.Client, encrypted bool) error) (*client.Client, error) {
	addr := net.JoinHostPort(account.Host, fmt.Sprintf("%d", account.Port))
	timeout := f.commandTimeout()

	// Both paths wrap the socket so the fetch watchdog can tell a slow link
	// that is still delivering bytes from a dead one.
	activity := &connActivity{}
	var conn net.Conn
	if account.UseTLS {
		dialer := &net.Dialer{Timeout: timeout, Control: netguard.MailDialControl}
		tlsConn, err := tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: account.Host, MinVersion: tls.VersionTLS12})
		if err != nil {
			return nil, fmt.Errorf("connect TLS to IMAP server %s: %w", addr, err)
		}
		conn = tlsConn
	} else {
		plainConn, err := (&net.Dialer{Timeout: timeout, Control: netguard.MailDialControl}).Dial("tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("connect plain IMAP to server %s: %w", addr, err)
		}
		if !plainLoginAllowed(plainConn.RemoteAddr()) {
			_ = plainConn.Close()
			return nil, fmt.Errorf("%w: %s", errCleartextLogin, addr)
		}
		conn = plainConn
	}
	conn = &activityConn{Conn: conn, activity: activity}
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("set IMAP greeting deadline for %s: %w", addr, err)
	}
	c, err := newBoundedClient(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("initialize IMAP client for %s: %w", addr, err)
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		terminateClient(c)
		return nil, fmt.Errorf("clear IMAP greeting deadline for %s: %w", addr, err)
	}
	connActivityRegistry.Store(c, activity)
	c.Timeout = timeout
	if err := authenticate(c, transportEncrypted(conn)); err != nil {
		terminateClient(c)
		wrapped := fmt.Errorf("login to IMAP server %s: %w", addr, err)
		// Neither a server that does not offer XOAUTH2 nor a transport this
		// side refuses to put a token on has rejected the credential, so
		// neither must look like a stale token: the retry would spend a real
		// refresh at Google and open a second connection that fails
		// identically, once per mailbox. Both answers are the same on every
		// attempt, so there is nothing a fresh token could change.
		if errors.Is(err, xoauth2.ErrUnsupported) || errors.Is(err, xoauth2.ErrCleartext) {
			return nil, wrapped
		}
		return nil, googletoken.AuthError{Err: wrapped}
	}
	return c, nil
}

var errCleartextLogin = errors.New("turn on TLS for this mailbox (usually port 993): a password is only sent unencrypted to a server on your own network")

// plainLoginAllowed holds an account to the rule its settings are saved under,
// because one saved before the rule existed never met it. The address that was
// connected to decides and not the name: a name that sounds local can resolve
// to a public server, and a public one to a server on the local network.
func plainLoginAllowed(remote net.Addr) bool {
	tcp, ok := remote.(*net.TCPAddr)
	return ok && netguard.LocalAddress(tcp.IP)
}

// transportEncrypted reports whether conn carries a completed TLS handshake.
// It has to unwrap: the socket is wrapped for the fetch watchdog before the
// client ever sees it, and a wrapper is not a *tls.Conn to a type assertion.
// Asking the connection beats trusting the account's UseTLS flag, which says
// what was intended rather than what was negotiated.
func transportEncrypted(conn net.Conn) bool {
	for conn != nil {
		switch typed := conn.(type) {
		case *tls.Conn:
			return typed.ConnectionState().HandshakeComplete
		case *activityConn:
			conn = typed.Conn
		default:
			return false
		}
	}
	return false
}

// sessionClient returns an authenticated connection for one operation and the
// release that must run when the operation ends. When the context carries a
// syncer.AccountSessionScope, the turn's cached connection is reused and a
// healthy connection is put back for the next operation — every operation used
// to pay its own TCP handshake, TLS negotiation and LOGIN, which is what mail
// hosts throttle. Without a scope (or when the account's slot is busy, e.g. a
// nested call from inside a fetch handler) the historical
// connection-per-operation behavior applies unchanged. Each operation still
// selects its mailbox and proves its generation, so reuse costs nothing in
// safety: only the login is saved.
func (f *Fetcher) sessionClient(ctx context.Context, account store.MailAccount) (*client.Client, func(), error) {
	scope := syncer.AccountSessionScopeFrom(ctx)
	if scope == nil {
		c, err := f.loginWithinContext(ctx, account)
		if err != nil {
			return nil, nil, syncer.AccountUnreachable(err)
		}
		return c, terminateClientOnContext(ctx, c), nil
	}
	session, cached, slot := scope.Acquire(account.ID)
	if !slot {
		c, err := f.loginWithinContext(ctx, account)
		if err != nil {
			return nil, nil, syncer.AccountUnreachable(err)
		}
		return c, terminateClientOnContext(ctx, c), nil
	}
	c, ok := session.(*client.Client)
	if cached && (!ok || c == nil || c.State() == imap.LogoutState) {
		// A cached connection the server has since dropped is not worth a
		// retry dance: discard it and log in fresh for this operation.
		if ok && c != nil {
			_ = terminateClient(c)
		}
		cached = false
	}
	if !cached {
		fresh, err := f.loginWithinContext(ctx, account)
		if err != nil {
			scope.Discard(account.ID)
			return nil, nil, syncer.AccountUnreachable(err)
		}
		c = fresh
	}
	accountID := account.ID
	stopWatching := watchClientContextTracked(ctx, c)
	release := func() {
		terminated := stopWatching()
		// A tagged NO leaves the connection healthy; only a connection the
		// watcher or the operation itself tore down (go-imap parks it in the
		// logout state) is dropped instead of cached.
		if terminated || c.State() == imap.LogoutState {
			_ = terminateClient(c)
			scope.Discard(accountID)
			return
		}
		scope.Release(accountID, c, func() { _ = terminateClient(c) })
	}
	return c, release, nil
}

// loginWithinContext bounds dialing and authentication by the shorter of the
// configured command timeout and the caller's deadline. Once connected, callers
// should also use terminateClientOnContext so cancellation interrupts a command
// already in progress.
func (f *Fetcher) loginWithinContext(ctx context.Context, account store.MailAccount) (*client.Client, error) {
	bounded, err := f.boundedByContext(ctx)
	if err != nil {
		return nil, err
	}
	return bounded.loginByContext(ctx, account)
}

// terminateClientOnContext makes one-shot IMAP sessions obey cancellation even
// though go-imap v1 has no context-aware command API. Cleanup closes the socket
// directly instead of issuing LOGOUT, which could otherwise add another blocked
// network command after the useful work has already failed or completed.
func terminateClientOnContext(ctx context.Context, c *client.Client) func() {
	if c == nil {
		return func() {}
	}
	stopWatching := watchClientContext(ctx, c)
	return func() {
		stopWatching()
		terminateClient(c)
	}
}

// terminateClient marks a locally initiated close before dropping the socket.
// go-imap otherwise logs the resulting net.ErrClosed as if the peer failed.
func terminateClient(c *client.Client) error {
	if c == nil {
		return nil
	}
	connActivityRegistry.Delete(c)
	c.SetState(imap.LogoutState, nil)
	return c.Terminate()
}

// watchClientContextTracked is watchClientContext with an answer: the returned
// stop reports whether cancellation already terminated the connection, so a
// session cache knows not to keep it.
func watchClientContextTracked(ctx context.Context, c *client.Client) func() bool {
	if c == nil {
		return func() bool { return false }
	}
	if ctx == nil {
		ctx = context.Background()
	}
	terminated := make(chan struct{})
	stopTerminate := context.AfterFunc(ctx, func() {
		terminateClient(c)
		close(terminated)
	})
	return func() bool {
		if stopTerminate() {
			return false
		}
		<-terminated
		return true
	}
}

func watchClientContext(ctx context.Context, c *client.Client) func() {
	if c == nil {
		return func() {}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	terminated := make(chan struct{})
	stopTerminate := context.AfterFunc(ctx, func() {
		terminateClient(c)
		close(terminated)
	})
	return func() {
		if !stopTerminate() {
			<-terminated
		}
	}
}

func (f *Fetcher) commandTimeout() time.Duration {
	if f != nil && f.Timeout > 0 {
		return f.Timeout
	}
	return defaultIMAPCommandTimeout
}

func hasAttr(attrs []string, target string) bool {
	for _, attr := range attrs {
		if strings.EqualFold(attr, target) {
			return true
		}
	}
	return false
}

func describeBatch(uids []uint32) string {
	if len(uids) == 0 {
		return "empty"
	}
	if len(uids) == 1 {
		return fmt.Sprintf("%d", uids[0])
	}
	return fmt.Sprintf("%d..%d (%d messages)", uids[0], uids[len(uids)-1], len(uids))
}
