package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"rolltop/backend/store"
	"rolltop/backend/syncer"

	"rolltop/internal/testlog"
)

// disconnectingMoveFetcher loses the client in the middle of the move, the way
// a phone does when the reader leaves the app, and then moves the message only
// if the move is still wanted.
type disconnectingMoveFetcher struct {
	syncer.Fetcher
	disconnect context.CancelFunc
}

func (f *disconnectingMoveFetcher) MoveMessageWithReceipt(ctx context.Context, _ store.MailAccount, _ string, _ string, uid uint32, validity uint32) (*syncer.MoveReceipt, error) {
	f.disconnect()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &syncer.MoveReceipt{DestinationUIDValidity: validity, DestinationUID: uid}, nil
}

// Leaving the app commits a delete and drops the connection in the same moment.
// The move belongs to the reader's decision and not to that connection, and the
// request sent again on the way back has to read as done rather than as failed.
func TestMoveOutlivesTheConnectionThatAskedForIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		body func(f archiveAfterSendFixture) map[string]any
		call func(f archiveAfterSendFixture, w http.ResponseWriter, r *http.Request)
	}{
		{
			name: "one message",
			body: func(f archiveAfterSendFixture) map[string]any { return map[string]any{"mailbox_id": f.archive.ID} },
			call: func(f archiveAfterSendFixture, w http.ResponseWriter, r *http.Request) {
				f.server.apiMoveMessage(w, r, f.message.ID)
			},
		},
		{
			name: "bulk",
			body: func(f archiveAfterSendFixture) map[string]any {
				return map[string]any{"mailbox_id": f.archive.ID, "message_ids": []int64{f.message.ID}}
			},
			call: func(f archiveAfterSendFixture, w http.ResponseWriter, r *http.Request) {
				f.server.apiBulkMoveMessages(w, r)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newArchiveAfterSendFixture(t, true)
			fetcher := &disconnectingMoveFetcher{}
			f.server.syncer.Fetcher = fetcher
			for _, attempt := range []string{"interrupted", "sent again"} {
				payload, err := json.Marshal(tc.body(f))
				if err != nil {
					t.Fatal(err)
				}
				ctx, disconnect := context.WithCancel(context.WithValue(f.ctx, userContextKey, currentUser{User: f.owner}))
				defer disconnect()
				fetcher.disconnect = disconnect
				req := httptest.NewRequest(http.MethodPost, "/api/messages/bulk-move", bytes.NewReader(payload)).WithContext(ctx)
				req.AddCookie(&http.Cookie{Name: csrfCookie, Value: "move-disconnect"})
				req.Header.Set("X-CSRF-Token", f.server.csrfForBase("move-disconnect"))
				res := httptest.NewRecorder()
				tc.call(f, res, req)
				if res.Code != http.StatusOK {
					t.Fatalf("%s: status = %d body=%s", attempt, res.Code, res.Body.String())
				}
				if f.stillInInbox(t) {
					t.Fatalf("%s: message is still in the Inbox", attempt)
				}
			}
		})
	}
}

// refreshRecordingFetcher moves mail, refuses the UIDs it is told to, and names
// the folders somebody asked the server about. Nothing here can be mirrored, so
// every such question fails; that it was asked is what the tests look at.
type refreshRecordingFetcher struct {
	syncer.Fetcher
	refuse map[uint32]bool
	onMove func()

	mu    sync.Mutex
	moved []uint32
	asked chan string
}

func (f *refreshRecordingFetcher) MoveMessageWithReceipt(ctx context.Context, _ store.MailAccount, _ string, _ string, uid uint32, validity uint32) (*syncer.MoveReceipt, error) {
	if f.onMove != nil {
		f.onMove()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.refuse[uid] {
		return nil, errors.New("NO message is locked")
	}
	f.mu.Lock()
	f.moved = append(f.moved, uid)
	f.mu.Unlock()
	return &syncer.MoveReceipt{DestinationUIDValidity: validity, DestinationUID: uid}, nil
}

func (f *refreshRecordingFetcher) movedUIDs() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.moved)
}

func (f *refreshRecordingFetcher) ListMailboxes(context.Context, store.MailAccount) ([]syncer.MailboxInfo, error) {
	return nil, errors.New("not mirrored in this test")
}

func (f *refreshRecordingFetcher) MailboxStatus(_ context.Context, _ store.MailAccount, mailbox string) (syncer.MailboxStatus, error) {
	select {
	case f.asked <- mailbox:
	default:
	}
	return syncer.MailboxStatus{}, errors.New("not mirrored in this test")
}

func newMoveRunnerFixture(t *testing.T) (archiveAfterSendFixture, *refreshRecordingFetcher) {
	t.Helper()
	f := newArchiveAfterSendFixture(t, true)
	fetcher := &refreshRecordingFetcher{refuse: map[uint32]bool{}, asked: make(chan string, 16)}
	f.server.syncer.Fetcher = fetcher
	runnerContext, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	f.server.syncRunner = syncer.NewRunnerWithContext(runnerContext, f.server.syncer)
	return f, fetcher
}

// addInboxMessages stores more mail beside the fixture's own message.
func addInboxMessages(t *testing.T, f archiveAfterSendFixture, count int) []int64 {
	t.Helper()
	ids := []int64{f.message.ID}
	for i := 0; i < count; i++ {
		name := string(rune('b' + i))
		blobRecord, err := f.db.CreateBlob(f.ctx, store.BlobRecord{
			UserID: f.owner.ID, Kind: "message", Path: "blobs/reply/" + name, SHA256: "reply-sha-" + name, Size: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		message, err := f.db.CreateMessage(f.ctx, store.CreateMessage{
			UserID: f.owner.ID, AccountID: f.message.AccountID, MailboxID: f.inbox.ID, BlobID: blobRecord.ID,
			MessageIDHeader: "<" + name + "@partner.test>", ThreadKey: "msgid:<" + name + "@partner.test>",
			Subject: "Question " + name, FromAddr: "sender@partner.test", ToAddr: "owner@example.test",
			Date: now, InternalDate: now, UID: uint32(i + 2), UIDValidity: 42, Size: 10, BlobPath: blobRecord.Path,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, message.ID)
	}
	return ids
}

// moveAsReader sends one bulk move the way the browser does and returns its
// answer. requestID may be empty.
func moveAsReader(t *testing.T, f archiveAfterSendFixture, ctx context.Context, ids []int64, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	return askAsReader(t, f, ctx, f.server.apiBulkMoveMessages, map[string]any{"mailbox_id": f.archive.ID, "message_ids": ids}, requestID)
}

func askAsReader(t *testing.T, f archiveAfterSendFixture, ctx context.Context, route http.HandlerFunc, body map[string]any, requestID string) *httptest.ResponseRecorder {
	t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/messages/bulk-move", bytes.NewReader(payload)).
		WithContext(context.WithValue(ctx, userContextKey, currentUser{User: f.owner}))
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: "move-disconnect"})
	req.Header.Set("X-CSRF-Token", f.server.csrfForBase("move-disconnect"))
	if requestID != "" {
		req.Header.Set(repeatedRequestHeader, requestID)
	}
	res := httptest.NewRecorder()
	f.server.answerOnce(res, req, route)
	return res
}

// A delete that has to wait behind other work is the one a phone abandons: the
// connection is long gone when its turn comes, and the mail still has to go.
func TestMoveWaitsForItsTurnWithoutItsClient(t *testing.T) {
	for _, tc := range []struct {
		name string
		move func(t *testing.T, f archiveAfterSendFixture, ctx context.Context) *httptest.ResponseRecorder
	}{
		{"messages", func(t *testing.T, f archiveAfterSendFixture, ctx context.Context) *httptest.ResponseRecorder {
			return moveAsReader(t, f, ctx, []int64{f.message.ID}, "")
		}},
		{"a whole filter", func(t *testing.T, f archiveAfterSendFixture, ctx context.Context) *httptest.ResponseRecorder {
			return askAsReader(t, f, ctx, f.server.apiScopeArchiveMessages, map[string]any{
				"scope_mailbox_id": f.inbox.ID, "before": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			}, "")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, fetcher := newMoveRunnerFixture(t)
			release, err := f.server.syncRunner.BeginForegroundOperation(f.ctx, f.owner.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, disconnect := context.WithCancel(f.ctx)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() { answered <- tc.move(t, f, ctx) }()
			time.Sleep(50 * time.Millisecond)
			disconnect()
			select {
			case res := <-answered:
				t.Fatalf("the move gave up with its client: status = %d body=%s", res.Code, res.Body.String())
			case <-time.After(100 * time.Millisecond):
			}
			release()
			select {
			case res := <-answered:
				if res.Code != http.StatusOK {
					t.Fatalf("status = %d body=%s", res.Code, res.Body.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the move never got its turn")
			}
			// A whole filter moves in a run of its own, which holds the turn.
			finished, err := f.server.syncRunner.BeginForegroundOperation(f.ctx, f.owner.ID)
			if err != nil {
				t.Fatal(err)
			}
			finished()
			if fetcher.movedUIDs() != 1 || f.stillInInbox(t) {
				t.Fatal("the message is still in the Inbox")
			}
		})
	}
}

// A server that stops does not wait for moves nobody is waiting for, and says
// in the log what became of them.
func TestMoveWithoutItsClientEndsWithTheServer(t *testing.T) {
	logs := testlog.Capture(t)
	f, fetcher := newMoveRunnerFixture(t)
	lifetime, stopServer := context.WithCancel(f.ctx)
	f.server.lifetime = lifetime
	release, err := f.server.syncRunner.BeginForegroundOperation(f.ctx, f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, disconnect := context.WithCancel(f.ctx)
	answered := make(chan int, 1)
	go func() { answered <- moveAsReader(t, f, ctx, []int64{f.message.ID}, "").Code }()
	time.Sleep(50 * time.Millisecond)
	disconnect()
	stopServer()
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("an abandoned move held the shutdown")
	}
	if fetcher.movedUIDs() != 0 {
		t.Fatal("the move went ahead without its turn")
	}
	if !strings.Contains(logs.String(), "move abandoned") {
		t.Fatalf("nothing was logged about the abandoned move: %q", logs.String())
	}
}

// The repeat of a large move belongs to the run the first request started. Given
// a turn of its own it would wait behind that run and report the delete failed.
func TestRepeatedBulkMoveJoinsTheRunItsFirstRequestStarted(t *testing.T) {
	f, fetcher := newMoveRunnerFixture(t)
	ids := addInboxMessages(t, f, 6)
	working := make(chan struct{})
	var once sync.Once
	hold := make(chan struct{})
	fetcher.onMove = func() {
		once.Do(func() { close(working) })
		<-hold
	}
	first := moveAsReader(t, f, f.ctx, ids, "decision-1")
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "run_id") {
		t.Fatalf("status = %d body=%s", first.Code, first.Body.String())
	}
	<-working
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() { answered <- moveAsReader(t, f, f.ctx, ids, "decision-1") }()
	select {
	case again := <-answered:
		if again.Code != http.StatusOK || again.Body.String() != first.Body.String() {
			t.Fatalf("the repeat was answered %d %s, want the first answer %s", again.Code, again.Body.String(), first.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the repeat waited behind the run it asked about")
	}
	close(hold)
	release, err := f.server.syncRunner.BeginForegroundOperation(f.ctx, f.owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if fetcher.movedUIDs() != len(ids) {
		t.Fatalf("moved %d messages, want each of the %d once", fetcher.movedUIDs(), len(ids))
	}
}

// One refused message decides nothing about the ones that moved before it: they
// have to turn up in the folder they went to.
func TestPartlyRefusedMoveRefreshesItsFolders(t *testing.T) {
	f, fetcher := newMoveRunnerFixture(t)
	ids := addInboxMessages(t, f, 2)
	fetcher.refuse[3] = true
	res := moveAsReader(t, f, f.ctx, ids, "")
	if res.Code != http.StatusBadGateway || fetcher.movedUIDs() != 2 {
		t.Fatalf("status = %d moved = %d body=%s", res.Code, fetcher.movedUIDs(), res.Body.String())
	}
	deadline := time.After(10 * time.Second)
	for {
		select {
		case name := <-fetcher.asked:
			if name == f.archive.Name {
				return
			}
		case <-deadline:
			t.Fatal("the destination folder was never refreshed")
		}
	}
}
