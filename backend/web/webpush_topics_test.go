package web

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

// An endpoint is told only about the topics it chose: a phone that wants its
// appointments and not its mail gets the calendar reminder and nothing about
// the mail that arrived, and the other way round.
func TestWebPushDeliversOnlyTheEndpointsTopics(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second)
	user, event := calendarReminderFixture(t, ctx, db, "push-topics@example.test", now)
	calendarOnly := saveNotifierTestSubscription(t, ctx, db, user.ID, "https://push.example.test/phone")
	mailOnly := saveNotifierTestSubscription(t, ctx, db, user.ID, "https://push.example.test/desktop")
	if !calendarOnly.Topics.Mail || !calendarOnly.Topics.Calendar {
		t.Fatalf("a new endpoint without a choice = %+v, want both topics", calendarOnly.Topics)
	}
	if _, err := db.SaveWebPushSubscriptionWithTopics(ctx, user.ID, calendarOnly, &store.WebPushTopics{Calendar: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SaveWebPushSubscriptionWithTopics(ctx, user.ID, mailOnly, &store.WebPushTopics{Mail: true}); err != nil {
		t.Fatal(err)
	}
	message := createNotificationTestMessage(t, ctx, db, user, 901, "Alice <alice@example.test>", "Lunch?")
	if _, _, err := db.RecordNewMailEvent(ctx, user.ID, message); err != nil {
		t.Fatal(err)
	}

	delivered := map[string][]webPushNotification{}
	server := &Server{
		store:                db,
		masterKey:            []byte("12345678901234567890123456789012"),
		calendarReminderWake: make(chan struct{}, 1),
		webPushSend: func(_ context.Context, _ *http.Client, _ []byte, sub store.WebPushSubscription, payload []byte, _ string) (webPushSendResult, error) {
			var note webPushNotification
			if err := json.Unmarshal(payload, &note); err != nil {
				t.Fatal(err)
			}
			delivered[sub.Endpoint] = append(delivered[sub.Endpoint], note)
			return webPushSendResult{StatusCode: http.StatusCreated}, nil
		},
	}
	if _, err := server.processDueCalendarReminders(ctx, now); err != nil {
		t.Fatal(err)
	}
	if retry := server.notifyCalendarReminderWebPush(ctx, user.ID); retry {
		t.Fatal("calendar reminder push requested retry")
	}
	if retry := server.notifyNewMailWebPush(ctx, user.ID); retry {
		t.Fatal("new mail push requested retry")
	}

	phone := delivered[calendarOnly.Endpoint]
	if len(phone) != 1 || phone[0].Kind != webPushKindCalendarReminder || phone[0].EventID != event.ID {
		t.Fatalf("calendar-only endpoint got %+v, want the reminder alone", phone)
	}
	desktop := delivered[mailOnly.Endpoint]
	if len(desktop) != 1 || desktop[0].Kind == webPushKindCalendarReminder {
		t.Fatalf("mail-only endpoint got %+v, want the new mail alone", desktop)
	}
}
