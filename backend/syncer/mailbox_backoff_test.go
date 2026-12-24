// File overview: Unit tests for the per-folder failure backoff.

package syncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"rolltop/backend/store"
)

func TestMailboxBackoffDoublesToItsCeiling(t *testing.T) {
	for _, test := range []struct {
		policy mailboxBackoffPolicy
		want   []time.Duration
	}{
		{folderBackoffPolicy, []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour}},
		{inboxBackoffPolicy, []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}},
	} {
		for index, want := range test.want {
			if got := test.policy.delay(index + 1); got != want {
				t.Errorf("delay after %d failures = %s, want %s", index+1, got, want)
			}
		}
		if got := test.policy.delay(1000); got != test.policy.max {
			t.Errorf("delay after a long streak = %s, want the ceiling %s", got, test.policy.max)
		}
	}
}

func TestMailboxBackoffIsScopedToOneFolderOfOneAccount(t *testing.T) {
	s := &Service{}
	waits := func(userID, accountID int64, mailbox string) bool {
		wait, _ := s.mailboxSyncWait(userID, accountID, mailbox)
		return wait > 0
	}
	if waits(7, 9, "Archive") {
		t.Fatal("a folder that never failed waits")
	}
	if pause := s.recordMailboxSyncFailure(7, 9, "Archive", errors.New("refused")); pause != folderBackoffPolicy.base {
		t.Fatalf("first pause = %s", pause)
	}
	if !waits(7, 9, " archive ") {
		t.Fatal("the failed folder does not wait")
	}
	if waits(7, 9, "Other") || waits(8, 9, "Archive") || waits(7, 10, "Archive") {
		t.Fatal("another folder, user or account waits for this one's failure")
	}

	// Somebody else asking for their folders changes nothing here.
	s.RetryMailboxesNow(8, 0)
	s.RetryMailboxesNow(7, 10)
	s.RetryMailboxesNow(7, 9, "Other")
	if !waits(7, 9, "Archive") {
		t.Fatal("a request for other folders ended the wait")
	}
	s.RetryMailboxesNow(7, 0)
	if waits(7, 9, "Archive") {
		t.Fatal("the reader's request did not end the wait")
	}
	if pause := s.recordMailboxSyncFailure(7, 9, "Archive", errors.New("refused")); pause != 2*folderBackoffPolicy.base {
		t.Fatalf("pause after a second failure = %s, want the streak to go on", pause)
	}
	s.recordMailboxSyncSuccess(7, 9, "Archive")
	if waits(7, 9, "Archive") {
		t.Fatal("a success did not end the wait")
	}
}

func TestMailboxTurnIsolatesOnlyWhatTheServerSaidAboutOneFolder(t *testing.T) {
	refused := errors.New("refused")
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, test := range map[string]struct {
		ctx                  context.Context
		err                  error
		recovery, progressed bool
		isolated, waits      bool
	}{
		"the folder was refused":           {ctx: context.Background(), err: mailboxRemoteFailure(refused), isolated: true, waits: true},
		"the connection dropped midway":    {ctx: context.Background(), err: mailboxRemoteFailure(refused), progressed: true, isolated: true},
		"the folder used up the turn":      {ctx: expired, err: mailboxRemoteFailure(refused), waits: true},
		"the turn was cancelled":           {ctx: canceled, err: mailboxRemoteFailure(refused)},
		"the login failed":                 {ctx: context.Background(), err: mailboxRemoteFailure(AccountUnreachable(refused))},
		"the generation moved":             {ctx: context.Background(), err: mailboxRemoteFailure(store.ErrMailboxGenerationChanged)},
		"something failed on this side":    {ctx: context.Background(), err: refused},
		"generation recovery times itself": {ctx: context.Background(), err: mailboxRemoteFailure(refused), recovery: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Service{}
			turn := &mailboxTurn{service: s, userID: 7, accountID: 9, recovery: test.recovery}
			if got := turn.isolate(test.ctx, "Archive", test.err, test.progressed); got != test.isolated {
				t.Errorf("isolated = %t, want %t", got, test.isolated)
			}
			if wait, _ := s.mailboxSyncWait(7, 9, "Archive"); (wait > 0) != test.waits {
				t.Errorf("wait = %s, want waiting %t", wait, test.waits)
			}
		})
	}
}

func TestThirdFolderInARowToLoseItsConnectionIsTheAccount(t *testing.T) {
	lost, refused := mailboxRemoteFailure(io.ErrUnexpectedEOF), mailboxRemoteFailure(errors.New("NO mailbox is locked"))
	goImapsOwn := mailboxRemoteFailure(errors.New("select mailbox: imap: connection closed"))
	for name, test := range map[string]struct {
		folders []error // what each folder failed with; nil synced
		account bool    // whether the last of them is reported for the account
	}{
		"three in a row":         {[]error{lost, goImapsOwn, lost}, true},
		"two":                    {[]error{lost, lost}, false},
		"one refused in between": {[]error{lost, lost, refused, lost}, false},
		"one synced in between":  {[]error{lost, lost, nil, lost, lost}, false},
		"refusals only":          {[]error{refused, refused, refused, refused}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Service{}
			var isolated bool
			for index, err := range test.folders {
				folder := fmt.Sprintf("Folder %d", index)
				if err == nil {
					s.recordMailboxSyncSuccess(7, 9, folder)
					continue
				}
				// Every folder is synced in a turn of its own.
				isolated = (&mailboxTurn{service: s, userID: 7, accountID: 9}).isolate(context.Background(), folder, err, false)
				if !isolated && index != len(test.folders)-1 {
					t.Fatalf("folder %d was already reported for the account", index)
				}
			}
			if isolated == test.account {
				t.Fatalf("last folder isolated = %t, want %t", isolated, !test.account)
			}
			for _, other := range []struct {
				userID, accountID int64
				waits             bool
			}{{7, 9, test.account}, {7, 10, false}, {8, 9, false}} {
				if wait, _ := s.mailboxSyncWait(other.userID, other.accountID, "Never tried"); (wait > 0) != other.waits {
					t.Errorf("user %d account %d: a folder that never failed waits %s, want waiting %t", other.userID, other.accountID, wait, other.waits)
				}
			}
			s.RetryMailboxesNow(7, 9, "INBOX")
			if wait, _ := s.mailboxSyncWait(7, 9, "INBOX"); wait > 0 {
				t.Errorf("the reader's request left the inbox waiting %s", wait)
			}
		})
	}
}

func TestAccountIsJudgedAnewAfterItsPause(t *testing.T) {
	s := &Service{}
	fail := func(folder string) bool {
		return (&mailboxTurn{service: s, userID: 7, accountID: 9}).isolate(context.Background(), folder, mailboxRemoteFailure(io.EOF), false)
	}
	fail("A")
	fail("B")
	if fail("C") {
		t.Fatal("the third folder was not reported for the account")
	}
	key := mailboxAccountKey{7, 9}
	over := s.lostConnections[key]
	over.pausedUntil = time.Now().Add(-time.Second)
	s.lostConnections[key] = over
	// The folders behind it may well answer, so one more failure is not enough.
	if !fail("A") {
		t.Fatal("one folder earned the account its next pause alone")
	}
	if wait, _ := s.mailboxSyncWait(7, 9, "D"); wait > 0 {
		t.Fatalf("a folder that was never asked waits %s", wait)
	}
}

func TestFailedFoldersAreNamedHoweverTheTurnEnds(t *testing.T) {
	turn := &mailboxTurn{failed: []string{"Archive: refused"}}
	const failed = "These folders could not be synced: Archive: refused"
	for _, test := range []struct{ status, text, wantStatus, wantText string }{
		{"ok", "", "failed", failed},
		{"ok", "Two folders are waiting.", "failed", joinRunNotes(failed, "Two folders are waiting.")},
		{"failed", "INBOX went away", "failed", joinRunNotes("INBOX went away", failed)},
		{"interrupted", "Server stopped.", "interrupted", "Server stopped."},
	} {
		if status, text := turn.note(test.status, test.text); status != test.wantStatus || text != test.wantText {
			t.Errorf("%s %q ends as %s %q, want %s %q", test.status, test.text, status, text, test.wantStatus, test.wantText)
		}
	}
	if status, text := (&mailboxTurn{}).note("ok", ""); status != "ok" || text != "" {
		t.Errorf("a turn without failures ends as %s %q", status, text)
	}
}
