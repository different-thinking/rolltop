// File overview: Per-folder failure tracking. A folder the server keeps
// refusing waits longer and longer between attempts while the account's other
// folders go on syncing.

package syncer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"rolltop/backend/store"
)

// mailboxBackoffPolicy is the pause after a folder's first failure and the
// ceiling its doubling stops at.
type mailboxBackoffPolicy struct {
	base time.Duration
	max  time.Duration
}

var (
	folderBackoffPolicy = mailboxBackoffPolicy{base: 15 * time.Minute, max: 4 * time.Hour}
	// The inbox is where new mail is waited for. One timeout there must not
	// cost a quarter of an hour, and no number of them an afternoon.
	inboxBackoffPolicy = mailboxBackoffPolicy{base: time.Minute, max: 15 * time.Minute}
)

// delay is the pause after the given number of failures in a row.
func (p mailboxBackoffPolicy) delay(failures int) time.Duration {
	pause := p.base
	for i := 1; i < failures && pause < p.max; i++ {
		pause *= 2
	}
	return min(pause, p.max)
}

type mailboxBackoffKey struct {
	userID    int64
	accountID int64
	mailbox   string
}

// mailboxBackoffState lives in memory only: a restart tries every folder once.
type mailboxBackoffState struct {
	failures    int
	nextAttempt time.Time
	lastError   string
}

func newMailboxBackoffKey(userID, accountID int64, mailbox string) mailboxBackoffKey {
	return mailboxBackoffKey{userID: userID, accountID: accountID, mailbox: strings.ToLower(strings.TrimSpace(mailbox))}
}

// mailboxSyncWait reports how long the folder still has to wait and the failure
// that earned it. Zero means go ahead.
func (s *Service) mailboxSyncWait(userID, accountID int64, mailbox string) (time.Duration, string) {
	s.mailboxBackoffMu.Lock()
	defer s.mailboxBackoffMu.Unlock()
	state, ok := s.mailboxBackoff[newMailboxBackoffKey(userID, accountID, mailbox)]
	if !ok {
		return 0, ""
	}
	wait := time.Until(state.nextAttempt)
	if wait <= 0 {
		return 0, ""
	}
	return wait, state.lastError
}

func (s *Service) recordMailboxSyncSuccess(userID, accountID int64, mailbox string) {
	s.mailboxBackoffMu.Lock()
	defer s.mailboxBackoffMu.Unlock()
	delete(s.mailboxBackoff, newMailboxBackoffKey(userID, accountID, mailbox))
}

// recordMailboxSyncFailure pushes the folder's next attempt out and returns the
// pause it chose.
func (s *Service) recordMailboxSyncFailure(userID, accountID int64, mailbox string, err error) time.Duration {
	key := newMailboxBackoffKey(userID, accountID, mailbox)
	policy := folderBackoffPolicy
	if key.mailbox == "inbox" {
		policy = inboxBackoffPolicy
	}
	s.mailboxBackoffMu.Lock()
	defer s.mailboxBackoffMu.Unlock()
	if s.mailboxBackoff == nil {
		s.mailboxBackoff = map[mailboxBackoffKey]mailboxBackoffState{}
	}
	state := s.mailboxBackoff[key]
	state.failures++
	pause := policy.delay(state.failures)
	state.nextAttempt = time.Now().Add(pause)
	state.lastError = err.Error()
	s.mailboxBackoff[key] = state
	return pause
}

// RetryMailboxesNow ends the pause of the reader's failing folders, because the
// reader asked for them. How often they failed is kept, so an attempt that fails
// again waits as long as it would have. No account means every account, no names
// every folder.
func (s *Service) RetryMailboxesNow(userID, accountID int64, mailboxes ...string) {
	if s == nil {
		return
	}
	wanted := requestedMailboxSet(mailboxes)
	s.mailboxBackoffMu.Lock()
	defer s.mailboxBackoffMu.Unlock()
	for key, state := range s.mailboxBackoff {
		if key.userID != userID || (accountID != 0 && key.accountID != accountID) ||
			(len(wanted) > 0 && !wanted[key.mailbox]) {
			continue
		}
		state.nextAttempt = time.Time{}
		s.mailboxBackoff[key] = state
	}
}

// dropWaitingMailboxes takes the folders still waiting for their next attempt
// out of a turn, before the server is asked anything about them, and says what
// they are waiting for.
func (s *Service) dropWaitingMailboxes(userID, accountID int64, names []string) (due, waiting []string) {
	for _, name := range names {
		wait, reason := s.mailboxSyncWait(userID, accountID, name)
		if wait <= 0 {
			due = append(due, name)
			continue
		}
		log.Printf("skip mailbox sync user_id=%d account_id=%d mailbox=%q reason=folder-backoff wait=%s: %s",
			userID, accountID, name, wait.Round(time.Second), reason)
		waiting = append(waiting, fmt.Sprintf("%s (%s)", name, reason))
	}
	return due, waiting
}

// errMailboxesWaiting ends a turn whose folders were all still waiting. The
// server was not asked anything, so the turn says nothing about the account.
var errMailboxesWaiting = errors.New("every requested folder is waiting for its next attempt")

// accountUnreachableError marks a login that failed.
type accountUnreachableError struct{ err error }

func (e *accountUnreachableError) Error() string { return e.err.Error() }
func (e *accountUnreachableError) Unwrap() error { return e.err }

// AccountUnreachable marks a failure to connect or log in. It meets every folder
// of the account alike, so it is the account that backs off and not whichever
// folder the turn happened to be working on.
func AccountUnreachable(err error) error {
	if err == nil || IsAccountUnreachable(err) {
		return err
	}
	return &accountUnreachableError{err: err}
}

// IsAccountUnreachable reports whether the account could not be logged in to.
func IsAccountUnreachable(err error) bool {
	var unreachable *accountUnreachableError
	return errors.As(err, &unreachable)
}

// mailboxRemoteError marks what the server answered about one folder, as opposed
// to a failure of the store, the index or a plugin on this side.
type mailboxRemoteError struct{ err error }

func (e *mailboxRemoteError) Error() string { return e.err.Error() }
func (e *mailboxRemoteError) Unwrap() error { return e.err }

// mailboxRemoteFailure marks an error a Fetcher returned about one folder. A
// refused login is the account's, and a generation that moved is a reason to
// stop the turn: neither is this folder failing.
func mailboxRemoteFailure(err error) error {
	if err == nil || IsAccountUnreachable(err) || errors.Is(err, store.ErrMailboxGenerationChanged) {
		return err
	}
	return &mailboxRemoteError{err: err}
}

func isMailboxRemoteFailure(err error) bool {
	var remote *mailboxRemoteError
	return errors.As(err, &remote)
}

// fetchFromMailbox runs one streaming fetch and keeps the two kinds of failure
// apart. A Fetcher returns what its handler returned through the same door as
// its own errors, and only its own are the folder's.
func fetchFromMailbox(handle func(FetchedMessage) error, fetch func(func(FetchedMessage) error) error) error {
	handlerFailed := false
	err := fetch(func(item FetchedMessage) error {
		err := handle(item)
		if err != nil {
			handlerFailed = true
		}
		return err
	})
	if handlerFailed {
		return err
	}
	return mailboxRemoteFailure(err)
}

// mailboxTurn collects the folders of one account turn that failed.
type mailboxTurn struct {
	service           *Service
	userID, accountID int64
	recovery          bool
	failed            []string
}

// isolate decides whether a folder's failure stays the folder's. It does when
// the server answered for that folder and the turn itself is still alive; then
// the folder waits and the turn goes on. madeProgress says the folder mirrored
// something before it failed: a connection dropped in the middle of a large
// mirror is not a folder that cannot be read, and the next turn resumes it.
func (t *mailboxTurn) isolate(ctx context.Context, mailbox string, err error, madeProgress bool) bool {
	// Generation recovery has a retry interval of its own, keyed on the error it
	// is given.
	if t.recovery || !isMailboxRemoteFailure(err) || errors.Is(ctx.Err(), context.Canceled) {
		return false
	}
	pause := time.Duration(0)
	if madeProgress {
		t.service.recordMailboxSyncSuccess(t.userID, t.accountID, mailbox)
	} else {
		pause = t.service.recordMailboxSyncFailure(t.userID, t.accountID, mailbox, err)
	}
	log.Printf("mailbox sync failed user_id=%d account_id=%d mailbox=%q next_attempt_in=%s: %v",
		t.userID, t.accountID, mailbox, pause, err)
	if ctx.Err() != nil {
		// The folder used up the whole turn. It waits, but nothing is left to
		// go on with.
		return false
	}
	t.failed = append(t.failed, mailbox+": "+err.Error())
	return true
}
