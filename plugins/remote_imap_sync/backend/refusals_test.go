// File overview: A message the destination never takes is left out and shown; a
// destination that takes nothing keeps the routine where it is.

package main

import (
	"context"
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

// refuseForLong runs the routine until its first refused message has been
// refused often enough.
func (f *refusalFixture) refuseForLong(t *testing.T) error {
	t.Helper()
	var err error
	for range refusalAttempts {
		if err = f.worker.runOnce("scheduled", 1); err == nil {
			t.Fatal("a run went through before the message was refused often enough")
		}
	}
	f.age(t, 2*refusalPeriod)
	return f.worker.runOnce("scheduled", 1)
}

func (f *refusalFixture) age(t *testing.T, by time.Duration) {
	t.Helper()
	if _, err := f.db.Exec(`UPDATE plugin_remote_imap_sync_refusals SET first_refused_at = first_refused_at - ?,
		last_refused_at = last_refused_at - ?`, int64(by/time.Second), int64(by/time.Second)); err != nil {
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
	if err := f.worker.runOnce("scheduled", 1); err == nil || f.position(t) != 1 {
		t.Fatalf("first refusal: err=%v position=%d, want a failed run that stays in front of it", err, f.position(t))
	}
	if view := f.view(t); len(view.Refused) != 1 || view.Refused[0].SkippedAt != 0 || !strings.Contains(view.LastError, "refuses a message") {
		t.Fatalf("a message refused once is not shown as waiting: %+v", view)
	}
	for range refusalAttempts + 3 {
		if err := f.worker.runOnce("scheduled", 1); err == nil {
			t.Fatal("a message was left out within minutes")
		}
	}
	f.age(t, 2*refusalPeriod)
	if err := f.worker.runOnce("scheduled", 1); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.copied) != "[1 3]" || f.position(t) != 3 {
		t.Fatalf("copied %v up to %d, want 1 and 3", f.copied, f.position(t))
	}
	view := f.view(t)
	if view.RefusedTotal != 1 || len(view.Refused) != 1 || view.SkippedTotal != 0 || view.TransferredTotal != 2 || view.LastError != "" {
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

func TestDestinationThatTakesNothingLeavesNothingOut(t *testing.T) {
	f := newRefusalFixture(t, 1, 2)
	f.answers[1], f.answers[2] = errTooLarge, errTooLarge
	for range 3 * refusalAttempts {
		_ = f.worker.runOnce("scheduled", 1)
		f.age(t, refusalPeriod)
	}
	if view := f.view(t); f.position(t) != 0 || len(view.Refused) != 2 || view.Refused[0].SkippedAt+view.Refused[1].SkippedAt != 0 {
		t.Fatalf("position %d, refused %+v; want both to wait", f.position(t), view.Refused)
	}
	// Once it takes mail again, nothing is missing.
	clear(f.answers)
	f.age(t, refusalRest)
	if err := f.worker.runOnce("scheduled", 1); err != nil {
		t.Fatal(err)
	}
	if view := f.view(t); fmt.Sprint(f.copied) != "[1 2]" || len(view.Refused) != 0 || f.position(t) != 2 {
		t.Fatalf("copied %v up to %d, still refused %+v", f.copied, f.position(t), view.Refused)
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
	if err := f.refuseForLong(t); err != nil {
		t.Fatal(err)
	}
	fetched := f.fetched
	if err := f.worker.runOnce("scheduled", 1); err != nil || f.fetched != fetched {
		t.Fatalf("err=%v, downloaded %d times more", err, f.fetched-fetched)
	}
	if err := f.worker.runOnce("manual", 1); err != nil || f.fetched != fetched+1 {
		t.Fatalf("Run now offered it %d times, %v", f.fetched-fetched, err)
	}
	f.source = append(f.source, 2)
	if err := f.worker.runOnce("idle", 1); err != nil {
		t.Fatal(err)
	}
	if view := f.view(t); fmt.Sprint(f.copied) != "[2]" || f.position(t) != 2 || view.Refused[0].SkippedAt == 0 {
		t.Fatalf("copied %v up to %d, refused %+v", f.copied, f.position(t), view.Refused)
	}
}

func TestRefusalOfDeletedMailStopsWaiting(t *testing.T) {
	f := newRefusalFixture(t, 1, 2)
	f.answers[1] = errTooLarge
	if err := f.worker.runOnce("scheduled", 1); err == nil {
		t.Fatal("the refusal went unnoticed")
	}
	f.source = []uint32{2}
	if err := f.worker.runOnce("scheduled", 1); err != nil {
		t.Fatal(err)
	}
	if view := f.view(t); f.position(t) != 2 || len(view.Refused) != 0 {
		t.Fatalf("position %d, refused %+v", f.position(t), view.Refused)
	}
}

func TestRefusalsAreRetriedMoreSlowly(t *testing.T) {
	w := &routineWorker{}
	full := fmt.Errorf("append: %w", imapclient.AppendRefusedError{Code: "OVERQUOTA"})
	if first, later := w.failureDelay(full, 1, 1), w.failureDelay(full, 2, 1); first != retryDelay(1) || later != pollInterval {
		t.Fatalf("pauses = %s, %s", first, later)
	}
	if got := w.failureDelay(imapclient.AppendRefusedError{Code: "UNAVAILABLE"}, 2, 1); got != retryDelay(2) {
		t.Fatalf("pause after a temporary refusal = %s", got)
	}
}

// TestHandledMailBehindARefusalDoesNotMoveThePosition covers mail an earlier
// run copied: it is stepped over, and proves nothing about the destination.
func TestHandledMailBehindARefusalDoesNotMoveThePosition(t *testing.T) {
	f := newRefusalFixture(t, 1, 2)
	f.answers[1] = errTooLarge
	if _, err := f.db.Exec(`INSERT INTO plugin_remote_imap_sync_messages
		(user_id, routine_id, source_uidvalidity, source_uid, source_fingerprint, marker, destination_uid, status, copied_at)
		VALUES (?, ?, 7, 2, 'copied', 'copied', 102, 'transferred', 1)`, f.owner.ID, f.item.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.refuseForLong(t); err != nil {
		t.Fatal(err)
	}
	if view := f.view(t); f.position(t) != 0 || len(view.Refused) != 1 || view.Refused[0].SkippedAt != 0 {
		t.Fatalf("position %d, refused %+v; want it to wait", f.position(t), view.Refused)
	}
	fetched := f.fetched
	if err := f.worker.runOnce("scheduled", 1); err != nil || f.fetched != fetched {
		t.Fatalf("err=%v, downloaded %d times more", err, f.fetched-fetched)
	}
	f.source = append(f.source, 3)
	if err := f.worker.runOnce("scheduled", 1); err != nil || fmt.Sprint(f.copied) != "[3]" || f.position(t) != 3 {
		t.Fatalf("err=%v, copied %v up to %d", err, f.copied, f.position(t))
	}
}
