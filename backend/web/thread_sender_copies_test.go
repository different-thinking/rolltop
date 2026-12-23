// File overview: Tests for the routes that show or change mail one of the
// reader's accounts sent to another - which end is drawn, what the loading
// dialog counts, and how far a star change reaches.

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rolltop/backend/store"
	"rolltop/backend/syncer"
)

type senderCopyEnv struct {
	*threadCopyEnv
	sent      store.MessageRecord
	delivered store.MessageRecord
}

// newSenderCopyEnv holds one mail at both ends: the Sent folder of the account
// that wrote it and the Inbox of the account it was written to.
func newSenderCopyEnv(t *testing.T) senderCopyEnv {
	t.Helper()
	env := newThreadCopyEnv(t)
	env.server.masterKey = bytes.Repeat([]byte{7}, 32)
	env.server.events = newEventHub()
	env.server.syncer = &syncer.Service{Store: env.db}
	when := time.Now().UTC().Truncate(time.Second)
	sent := env.storeCopy(t, env.mailbox(t, "[Gmail]/Gesendet", "sent"), "<note@gmail.test>", when)
	other, err := env.db.CreateMailAccount(env.ctx, store.MailAccount{
		UserID: env.user.ID, Email: "owner@work.test", Host: "imap.work.test", Port: 993,
		Username: "owner@work.test", EncryptedPassword: "secret", UseTLS: true, Mailbox: "*",
	})
	if err != nil {
		t.Fatal(err)
	}
	env.account = other.ID
	delivered := env.storeCopy(t, env.mailbox(t, "INBOX", "inbox"), "<note@gmail.test>", when)
	return senderCopyEnv{threadCopyEnv: env, sent: sent, delivered: delivered}
}

func (e senderCopyEnv) call(t *testing.T, method, target, body string) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(context.WithValue(req.Context(), userContextKey, currentUser{User: e.user}))
	const csrfBase = "sender-copy-csrf"
	req.AddCookie(&http.Cookie{Name: csrfCookie, Value: csrfBase})
	req.Header.Set("X-CSRF-Token", e.server.csrfForBase(csrfBase))
	res := httptest.NewRecorder()
	e.server.handleAPI(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("%s %s = %d: %s", method, target, res.Code, res.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMailToAnOwnAccountIsDrawnFromTheEndItWasOpenedAt(t *testing.T) {
	env := newSenderCopyEnv(t)
	for _, tc := range []struct{ opened, hidden store.MessageRecord }{
		{env.delivered, env.sent},
		{env.sent, env.delivered},
	} {
		views, reported, err := env.server.threadViewsForMessage(env.ctx, currentUser{User: env.user}, tc.opened, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(views) != 1 || views[0].Message.ID != tc.opened.ID || reported.ID != tc.opened.ID {
			t.Fatalf("opening %d drew %d messages and reported %d, want the opened row alone", tc.opened.ID, len(views), reported.ID)
		}
		if got := views[0].CopyIDs; len(got) != 2 || got[0] != tc.opened.ID || got[1] != tc.hidden.ID {
			t.Fatalf("copy ids = %v, want %v", got, []int64{tc.opened.ID, tc.hidden.ID})
		}
	}
	for _, id := range []int64{env.sent.ID, env.delivered.ID} {
		stored, err := env.db.GetMessageForUser(env.ctx, env.user.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		if !stored.IsRead {
			t.Fatalf("message %d is still unread after the thread was opened", id)
		}
	}
}

// The dialog that announces a load names a number of messages, and the prefetch
// downloads bodies. Both have to see one mail here, not one per account.
func TestLoadStatusAndPrefetchCountAMailHeldTwiceOnce(t *testing.T) {
	env := newSenderCopyEnv(t)
	base := "/api/messages/" + strconvInt64(env.delivered.ID)
	status := env.call(t, http.MethodGet, base+"/load-status", "")
	if status["conversation"] != float64(1) || status["imap_fetch_count"] != float64(1) {
		t.Fatalf("load status = %v, want one message", status)
	}
	if got := env.call(t, http.MethodGet, base+"/prefetch", "")["thread_messages"]; got != float64(1) {
		t.Fatalf("prefetch hydrated %v messages, want one", got)
	}
}

// Starring marks the message that was starred and nothing on the other account's
// server. Taking the star off clears both ends, whoever set the second one.
func TestStarOnMailToAnOwnAccount(t *testing.T) {
	env := newSenderCopyEnv(t)
	starred := func(id int64) bool {
		t.Helper()
		stored, err := env.db.GetMessageForUser(env.ctx, env.user.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		return stored.IsStarred
	}
	route := "/api/messages/" + strconvInt64(env.delivered.ID) + "/star"
	env.call(t, http.MethodPost, route, `{"starred":true}`)
	if !starred(env.delivered.ID) || starred(env.sent.ID) {
		t.Fatalf("after starring: delivery %t, Sent copy %t, want only the delivery", starred(env.delivered.ID), starred(env.sent.ID))
	}
	if err := env.db.MarkMessageStarredForUser(env.ctx, env.user.ID, env.sent.ID, true, false); err != nil {
		t.Fatal(err)
	}
	env.call(t, http.MethodPost, route, `{"starred":false}`)
	if starred(env.delivered.ID) || starred(env.sent.ID) {
		t.Fatalf("after clearing: delivery %t, Sent copy %t, want neither", starred(env.delivered.ID), starred(env.sent.ID))
	}
}
