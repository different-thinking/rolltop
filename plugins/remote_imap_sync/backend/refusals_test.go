// File overview: A message the destination never takes is left out and shown; a
// destination that takes nothing keeps the routine where it is.

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"rolltop/backend/imapclient"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

var errTooLarge = imapclient.AppendRefusedError{Code: "TOOBIG", Info: "Message too large\x00"}

type refusalFixture struct {
	backendFixture
	item    routine
	worker  *routineWorker
	source  []uint32
	answers map[uint32]error
	copied  []uint32
	fetched int
}

func (f *refusalFixture) UIDValidity() uint32 { return 9 }
func (f *refusalFixture) Close() error        { return nil }

func (f *refusalFixture) AppendMessageWithSyncMarkerAt(_ context.Context, raw []byte, _ string, _, _ time.Time, _ []string) (syncer.FetchedMessage, error) {
	var uid uint32
	if _, err := fmt.Sscanf(string(raw), "Subject: Mail %d", &uid); err != nil {
		return syncer.FetchedMessage{}, err
	}
	if err := f.answers[uid]; err != nil {
		return syncer.FetchedMessage{}, fmt.Errorf("append: %w", err)
	}
	f.copied = append(f.copied, uid)
	return syncer.FetchedMessage{UID: uid + 100, UIDValidity: 9, Raw: raw}, nil
}

func newRefusalFixture(t *testing.T, source ...uint32) *refusalFixture {
	t.Helper()
	f := &refusalFixture{backendFixture: newBackendFixture(t), source: source, answers: map[uint32]error{}}
	f.item = createRecoveryDeferredRoutine(t, f.backendFixture)
	f.worker = newRoutineWorker(context.Background(), newForegroundRecoveryHost(), f.store, nil, f.item)
	t.Cleanup(f.worker.cancel)
	f.worker.searchSourceMailbox = func(_ context.Context, _ store.MailAccount, _ string, after uint32, _ time.Time) (imapclient.MailboxUIDSearch, error) {
		found := imapclient.MailboxUIDSearch{UIDValidity: 7}
		for _, uid := range f.source {
			if uid > after {
				found.UIDs = append(found.UIDs, uid)
			}
		}
		return found, nil
	}
	f.worker.fetchSourceMessages = func(_ context.Context, _ store.MailAccount, _ string, uids []uint32, handle func(syncer.FetchedMessage) error) error {
		for _, uid := range uids {
			f.fetched++
			raw := fmt.Sprintf("Subject: Mail %d\r\nFrom: Caf\xe9 <sender@example.test>\r\n"+
				"Content-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\n\r\nbody\r\n--x--\r\n", uid)
			if err := handle(syncer.FetchedMessage{UID: uid, UIDValidity: 7, Raw: []byte(raw), InternalDate: time.Unix(1700000000, 0)}); err != nil {
				return err
			}
		}
		return nil
	}
	f.worker.openDestination = func(context.Context, store.MailAccount, string) (destinationSession, error) { return f, nil }
	return f
}

// poll runs the routine once, that long after the run before.
func (f *refusalFixture) poll(t *testing.T, after time.Duration) {
	t.Helper()
	f.age(t, after)
	if err := f.worker.runOnce("scheduled", 1); err != nil {
		t.Fatal(err)
	}
}

func (f *refusalFixture) wantCopied(t *testing.T, copied string, position uint32) {
	t.Helper()
	if fmt.Sprint(f.copied) != copied || f.position(t) != position {
		t.Fatalf("copied %v, position %d; want %s, %d", f.copied, f.position(t), copied, position)
	}
}

func (f *refusalFixture) age(t *testing.T, by time.Duration) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE plugin_remote_imap_sync_refusals SET first_refused_at = first_refused_at - ?,
		last_refused_at = last_refused_at - ?`, int64(by/time.Second), int64(by/time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE plugin_remote_imap_sync_messages SET copied_at = copied_at - ?`, int64(by/time.Second)); err != nil {
		t.Fatal(err)
	}
}

func (f *refusalFixture) view(t *testing.T) routineView {
	t.Helper()
	item, err := getRoutine(context.Background(), f.db, f.owner.ID, f.item.ID)
	if err != nil {
		t.Fatal(err)
	}
	view, err := presentRoutine(context.Background(), f.store, f.db, item)
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func (f *refusalFixture) position(t *testing.T) uint32 {
	t.Helper()
	item, err := getRoutine(context.Background(), f.db, f.owner.ID, f.item.ID)
	if err != nil {
		t.Fatal(err)
	}
	return item.LastSourceUID
}

func TestRefusedMessageIsLeftOutAndShown(t *testing.T) {
	f := newRefusalFixture(t, 1, 2, 3)
	f.answers[2] = errTooLarge
	f.poll(t, 0)
	f.wantCopied(t, "[1 3]", 1)
	if view := f.view(t); len(view.Refused) != 1 || view.Refused[0].SkippedAt != 0 || view.LastError != "" {
		t.Fatalf("a message refused once is not shown as waiting: %+v", view)
	}
	// What was copied behind it is not downloaded again, and it is not either
	// before its pause is over.
	f.poll(t, time.Minute)
	if f.fetched != 3 {
		t.Fatalf("downloaded %d messages, want 3", f.fetched)
	}
	for range refusalAttempts {
		f.poll(t, pollInterval)
	}
	if view := f.view(t); view.Refused[0].SkippedAt != 0 {
		t.Fatalf("left out although nothing was accepted since: %+v", view.Refused)
	}
	f.source = append(f.source, 4)
	f.poll(t, pollInterval)
	f.wantCopied(t, "[1 3 4]", 1)
	f.poll(t, pollInterval)
	f.wantCopied(t, "[1 3 4]", 4)
	view := f.view(t)
	if view.RefusedTotal != 1 || len(view.Refused) != 1 || view.SkippedTotal != 0 || view.TransferredTotal != 3 || view.LastError != "" {
		t.Fatalf("routine = %+v", view)
	}
	left := view.Refused[0]
	if left.Subject != "Mail 2" || !strings.Contains(left.Sender, "Café") || left.Reason != "Message too large" ||
		left.SkippedAt == 0 || left.MessageDate != 1700000000 || left.SizeBytes == 0 {
		t.Fatalf("left out = %+v", left)
	}
	if list, total, err := listRefusals(context.Background(), f.db, f.other.ID, f.item.ID); err != nil || total != 0 || len(list) != 0 {
		t.Fatalf("another user reads %v (%d), %v", list, total, err)
	}
	tx, err := f.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := resetRoutineProgress(context.Background(), tx, f.owner.ID, f.item.ID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if view := f.view(t); view.RefusedTotal != 0 {
		t.Fatalf("a routine that starts over still lists %+v", view.Refused)
	}
}

func TestMessagesRefusedInARowDoNotHoldUpWhatFollows(t *testing.T) {
	f := newRefusalFixture(t)
	for uid := uint32(1); uid <= 30; uid++ {
		f.source, f.answers[uid] = append(f.source, uid), errTooLarge
	}
	f.source = append(f.source, 31)
	f.poll(t, 0)
	f.wantCopied(t, "[31]", 0)
	for range refusalAttempts {
		f.poll(t, pollInterval)
	}
	f.source = append(f.source, 32)
	f.poll(t, pollInterval)
	f.poll(t, pollInterval)
	f.wantCopied(t, "[31 32]", 32)
	if view := f.view(t); view.RefusedTotal != 30 {
		t.Fatalf("listed %d, want 30", view.RefusedTotal)
	}
}

func TestDestinationThatTakesNothingLeavesNothingOut(t *testing.T) {
	f := newRefusalFixture(t)
	for uid := uint32(1); uid <= maxOpenRefusals+20; uid++ {
		f.source, f.answers[uid] = append(f.source, uid), errTooLarge
	}
	for range 2 * refusalAttempts {
		if err := f.worker.runOnce("scheduled", 1); !errors.Is(err, errDestinationTakesNothing) {
			t.Fatalf("a destination that takes nothing reads as %v", err)
		}
		f.age(t, pollInterval)
	}
	view := f.view(t)
	if f.position(t) != 0 || view.RefusedTotal != maxOpenRefusals || view.Refused[0].SkippedAt != 0 || !strings.Contains(view.LastError, "every message") {
		t.Fatalf("position %d, refused %d, %q", f.position(t), view.RefusedTotal, view.LastError)
	}
	// Once it takes mail again, nothing is missing.
	clear(f.answers)
	f.poll(t, refusalRest)
	f.poll(t, pollInterval)
	if view := f.view(t); len(f.copied) != maxOpenRefusals+20 || len(view.Refused) != 0 || f.position(t) != maxOpenRefusals+20 {
		t.Fatalf("copied %d up to %d, still refused %d", len(f.copied), f.position(t), view.RefusedTotal)
	}
}

func TestOnlyRefusalsOfTheMessageCount(t *testing.T) {
	for name, answer := range map[string]error{
		"full":       imapclient.AppendRefusedError{Code: "OVERQUOTA", Info: "Quota exceeded"},
		"temporary":  imapclient.AppendRefusedError{Info: "Temporary failure, try again later"},
		"connection": fmt.Errorf("imap: connection closed"),
		"timeout":    context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefusalFixture(t, 1, 2)
			f.answers[1] = answer
			for range 2 * refusalAttempts {
				if err := f.worker.runOnce("scheduled", 1); err == nil {
					t.Fatal("the run went on past the message")
				}
				f.age(t, refusalPeriod)
			}
			view := f.view(t)
			if len(view.Refused) != 0 || f.position(t) != 0 || len(f.copied) != 0 {
				t.Fatalf("copied %v, refused %+v", f.copied, view.Refused)
			}
			if name == "full" && !strings.Contains(view.LastError, "mailbox is full") {
				t.Fatalf("a full mailbox reads as %q", view.LastError)
			}
		})
	}
}

func TestRefusedMessageWithNothingBehindItRests(t *testing.T) {
	f := newRefusalFixture(t, 1)
	f.answers[1] = errTooLarge
	f.poll(t, 0)
	for range refusalAttempts {
		f.poll(t, pollInterval)
	}
	fetched := f.fetched
	f.poll(t, pollInterval)
	if f.fetched != fetched {
		t.Fatal("downloaded again although only other mail can decide about it")
	}
	if err := f.worker.runOnce("manual", 1); err != nil || f.fetched != fetched+1 {
		t.Fatalf("Run now offered it %d times, %v", f.fetched-fetched, err)
	}
	f.poll(t, refusalRest)
	if f.fetched != fetched+2 {
		t.Fatal("not offered again after its rest")
	}
}

func TestRefusalOfDeletedMailStopsWaiting(t *testing.T) {
	f := newRefusalFixture(t, 1, 2)
	f.answers[1] = errTooLarge
	f.poll(t, 0)
	f.wantCopied(t, "[2]", 0)
	f.source = []uint32{2, 3}
	f.poll(t, pollInterval)
	f.wantCopied(t, "[2 3]", 3)
	if view := f.view(t); len(view.Refused) != 0 {
		t.Fatalf("refused %+v", view.Refused)
	}
}

func TestRefusalsAreRetriedMoreSlowly(t *testing.T) {
	w := &routineWorker{}
	full := fmt.Errorf("append: %w", imapclient.AppendRefusedError{Code: "OVERQUOTA"})
	if first, later := w.failureDelay(full, 1, 1), w.failureDelay(full, 2, 1); first != retryDelay(1) || later != pollInterval {
		t.Fatalf("pauses = %s, %s", first, later)
	}
	if got := w.failureDelay(errDestinationTakesNothing, 2, 1); got != pollInterval {
		t.Fatalf("pause after a destination that takes nothing = %s", got)
	}
	if got := w.failureDelay(imapclient.AppendRefusedError{Code: "UNAVAILABLE"}, 2, 1); got != retryDelay(2) {
		t.Fatalf("pause after a temporary refusal = %s", got)
	}
}
