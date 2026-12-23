package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"rolltop/backend/store"
	"rolltop/backend/syncer"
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
