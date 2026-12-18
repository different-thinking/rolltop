package store

import (
	"context"
	"testing"
)

// What an endpoint is told about is the page's to choose and nobody else's: a
// re-registration that does not choose (the Android app) keeps the choice, and
// a topic switched back on starts from now rather than replaying what arrived
// while it was off.
func TestWebPushTopicsAreKeptAndReopenAtTheHighWaterMark(t *testing.T) {
	ctx := context.Background()
	db, err := openTestStore(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "push-topics-owner@example.test", "Owner", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateUser(ctx, "push-topics-other@example.test", "Other", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	base := WebPushSubscription{Endpoint: "https://push.example.test/topics", P256DH: testWebPushValues(5), Auth: testWebPushAuth(5)}
	sub, err := db.SaveWebPushSubscription(ctx, user.ID, base)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Topics != AllWebPushTopics {
		t.Fatalf("new endpoint topics = %+v, want both", sub.Topics)
	}
	// The other tenant's endpoint at the same address is its own row.
	otherSub, err := db.SaveWebPushSubscriptionWithTopics(ctx, other.ID, base, &WebPushTopics{Mail: true})
	if err != nil {
		t.Fatal(err)
	}

	sub, err = db.SaveWebPushSubscriptionWithTopics(ctx, user.ID, base, &WebPushTopics{Calendar: true})
	if err != nil {
		t.Fatal(err)
	}
	if sub.Topics != (WebPushTopics{Calendar: true}) {
		t.Fatalf("calendar-only topics = %+v", sub.Topics)
	}
	offAt := sub.LastNewMailEventID

	// Mail arrives while mail is off; the delivery path skips the endpoint, so
	// its cursor stays where it was.
	message := createNewMailEventMessage(t, ctx, db, user, 1101, "Arrived", "While off")
	arrived, _, err := db.RecordNewMailEvent(ctx, user.ID, message)
	if err != nil {
		t.Fatal(err)
	}

	sub, err = db.SaveWebPushSubscription(ctx, user.ID, base)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Topics != (WebPushTopics{Calendar: true}) || sub.LastNewMailEventID != offAt {
		t.Fatalf("re-registration without a choice = %+v cursor %d, want calendar only at %d", sub.Topics, sub.LastNewMailEventID, offAt)
	}

	calendarCursor := sub.LastCalendarReminderEventID
	sub, err = db.SaveWebPushSubscriptionWithTopics(ctx, user.ID, base, &AllWebPushTopics)
	if err != nil {
		t.Fatal(err)
	}
	if sub.Topics != AllWebPushTopics {
		t.Fatalf("topics after switching mail back on = %+v", sub.Topics)
	}
	if sub.LastNewMailEventID != arrived.ID {
		t.Fatalf("mail cursor after switching back on = %d, want the high-water mark %d", sub.LastNewMailEventID, arrived.ID)
	}
	if sub.LastCalendarReminderEventID != calendarCursor {
		t.Fatalf("calendar cursor moved from %d to %d though calendar stayed on", calendarCursor, sub.LastCalendarReminderEventID)
	}

	others, err := db.ListWebPushSubscriptions(ctx, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 1 || others[0].ID != otherSub.ID || others[0].Topics != (WebPushTopics{Mail: true}) {
		t.Fatalf("other tenant's endpoint = %+v", others)
	}
}
