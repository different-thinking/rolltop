// File overview: Tests for calendar and event persistence, tenant isolation,
// and the range query the week view depends on.

package store

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func openCalendarStore(t *testing.T) (*Store, context.Context) {
	t.Helper()
	ctx := context.Background()
	db, err := openTestStore(t)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, ctx
}

func mustUser(t *testing.T, db *Store, ctx context.Context, email string) int64 {
	t.Helper()
	user, err := db.CreateUser(ctx, email, "Calendar", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	return user.ID
}

func mustCalendar(t *testing.T, db *Store, ctx context.Context, userID, connectionID int64, googleID string) Calendar {
	t.Helper()
	calendar, err := db.UpsertCalendar(ctx, userID, CalendarUpsert{
		GoogleConnectionID: connectionID,
		RemoteCalendarID:   googleID,
		Summary:            googleID,
		AccessRole:         CalendarAccessRoleOwner,
		Selected:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return calendar
}

func mustEvent(t *testing.T, db *Store, ctx context.Context, userID int64, event CalendarEvent) CalendarEvent {
	t.Helper()
	stored, err := db.UpsertCalendarEvent(ctx, userID, event)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// Two tenants may subscribe to calendars that share every identifier. Neither
// may read, list, or delete the other's rows.
func TestCalendarsAreScopedByUser(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar@example.test")
	other := mustUser(t, db, ctx, "other-calendar@example.test")

	mine := mustCalendar(t, db, ctx, user, 1, "primary")
	theirs := mustCalendar(t, db, ctx, other, 1, "primary")
	if mine.ID == 0 || theirs.ID == 0 {
		t.Fatal("calendars were not stored")
	}

	if _, err := db.Calendar(ctx, other, mine.ID); !IsNotFound(err) {
		t.Fatalf("reading another tenant's calendar: err=%v, want not found", err)
	}
	if err := db.SetCalendarSelected(ctx, other, mine.ID, false); !IsNotFound(err) {
		t.Fatalf("hiding another tenant's calendar: err=%v, want not found", err)
	}
	if err := db.DeleteCalendar(ctx, other, mine.ID); !IsNotFound(err) {
		t.Fatalf("deleting another tenant's calendar: err=%v, want not found", err)
	}
	list, err := db.ListCalendars(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != theirs.ID {
		t.Fatalf("calendar list for the other tenant = %+v, want only their own", list)
	}

	start := time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: mine.ID, ExternalID: "abc", Summary: "Mine",
		StartAt: start, EndAt: start.Add(time.Hour),
	})
	// The other tenant naming a calendar id they do not own must read as empty,
	// not as the owner's events.
	events, err := db.ListCalendarEventsInRange(ctx, other, []int64{mine.ID},
		start.Add(-time.Hour), start.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 0 {
		t.Fatalf("cross-tenant range query returned %d events, want none", len(events))
	}
}

// The list sync runs on every poll and must not undo what the user chose. Only
// the fields Google owns are refreshed.
func TestUpsertCalendarKeepsLocalStateOnRefresh(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-refresh@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "primary")

	if err := db.SetCalendarSelected(ctx, user, calendar.ID, false); err != nil {
		t.Fatal(err)
	}
	window := time.Date(2025, 8, 17, 0, 0, 0, 0, time.UTC)
	if err := db.SaveCalendarSyncState(ctx, user, calendar.ID, CalendarSyncState{
		SyncToken:     "cursor-1",
		WindowStartAt: window,
		LastSyncAt:    window,
		LastSuccessAt: window,
		Status:        CalendarSyncStatusOK,
	}); err != nil {
		t.Fatal(err)
	}

	refreshed, err := db.UpsertCalendar(ctx, user, CalendarUpsert{
		GoogleConnectionID: 1,
		RemoteCalendarID:   "primary",
		Summary:            "Renamed at Google",
		Color:              "#ff0000",
		AccessRole:         CalendarAccessRoleOwner,
		Selected:           true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Summary != "Renamed at Google" || refreshed.Color != "#ff0000" {
		t.Fatalf("calendar = %+v, want the fields Google owns refreshed", refreshed)
	}
	if refreshed.Selected {
		t.Fatal("a list sync re-enabled a calendar the user had switched off")
	}
	if refreshed.SyncToken != "cursor-1" || !refreshed.WindowStartAt.Equal(window) {
		t.Fatalf("calendar = %+v, want the event cursor and window untouched", refreshed)
	}
}

// The week view asks for one range and expects everything that overlaps it,
// including events that started before the range and end inside it.
func TestListCalendarEventsInRangeReturnsOverlaps(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-range@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "primary")
	hidden := mustCalendar(t, db, ctx, user, 1, "other")

	from := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)
	inside := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "inside", Summary: "Inside",
		StartAt: from.Add(30 * time.Hour), EndAt: from.Add(31 * time.Hour),
	})
	straddling := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "straddling", Summary: "Started earlier",
		StartAt: from.Add(-48 * time.Hour), EndAt: from.Add(time.Hour),
	})
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "before", Summary: "Long gone",
		StartAt: from.Add(-72 * time.Hour), EndAt: from.Add(-71 * time.Hour),
	})
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: hidden.ID, ExternalID: "hidden", Summary: "Switched off",
		StartAt: from.Add(30 * time.Hour), EndAt: from.Add(31 * time.Hour),
	})

	events, err := db.ListCalendarEventsInRange(ctx, user, []int64{calendar.ID}, from, to)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, event := range events {
		got[event.ExternalID] = true
	}
	if !got["inside"] || !got["straddling"] {
		t.Fatalf("range query returned %v, want both overlapping events", got)
	}
	if got["before"] {
		t.Fatal("range query returned an event that ended before the range")
	}
	if got["hidden"] {
		t.Fatal("range query returned an event from a calendar that was not asked for")
	}
	if inside.ID == 0 || straddling.ID == 0 {
		t.Fatal("events were not stored")
	}

	// No visible calendars is a real state of the week view, and it must answer
	// with nothing rather than with everything.
	empty, err := db.ListCalendarEventsInRange(ctx, user, nil, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 {
		t.Fatalf("range query without calendars returned %d events, want none", len(empty))
	}
}

// An all-day event is stored at midnight UTC, so for a viewer far enough east
// its bounds sit outside the local week that has to show it. The padding is
// what keeps it in the answer.
func TestListCalendarEventsInRangeKeepsEdgeAllDayEvents(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-allday@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "primary")

	day := time.Date(2026, 8, 17, 0, 0, 0, 0, time.UTC)
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "holiday", Summary: "Holiday",
		StartAt: day, EndAt: day.AddDate(0, 0, 1), AllDay: true,
	})
	// A week that starts at local midnight in UTC+12 begins twelve hours before
	// the stored UTC midnight of its first day.
	from := day.Add(-12 * time.Hour)
	events, err := db.ListCalendarEventsInRange(ctx, user, []int64{calendar.ID}, from, from.AddDate(0, 0, 7))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ExternalID != "holiday" {
		t.Fatalf("range query returned %+v, want the all-day event on the edge", events)
	}
}

// Google is the leading system for events: an occurrence it sends again
// replaces the stored row outright rather than merging into it.
func TestUpsertCalendarEventReplacesTheMirror(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-upsert@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "primary")

	start := time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)
	first := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "abc", ETag: "v1",
		Summary: "Standup", Location: "Room 1", StartAt: start, EndAt: start.Add(time.Hour),
		Attendees: []CalendarAttendee{{Email: "someone@example.test", Response: CalendarResponseAccepted}},
	})
	second := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "abc", ETag: "v2",
		Summary: "Standup", StartAt: start, EndAt: start.Add(30 * time.Minute),
	})
	if second.ID != first.ID {
		t.Fatalf("upsert created a second row: %d then %d", first.ID, second.ID)
	}
	if second.Location != "" {
		t.Fatalf("location = %q, want the field cleared at Google to be cleared here", second.Location)
	}
	if len(second.Attendees) != 0 {
		t.Fatalf("attendees = %+v, want the removed guest list gone", second.Attendees)
	}
	if second.ETag != "v2" || !second.EndAt.Equal(start.Add(30*time.Minute)) {
		t.Fatalf("event = %+v, want the incoming copy", second)
	}
	if len(first.Attendees) != 1 || first.Attendees[0].Email != "someone@example.test" {
		t.Fatalf("attendees did not round-trip: %+v", first.Attendees)
	}
}

// Disconnecting an account takes its calendars with it. They are pure mirrors:
// left behind they could never sync again and could never be switched off.
func TestDeleteGoogleConnectionRemovesCalendars(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-disconnect@example.test")
	connection, err := db.UpsertGoogleConnection(ctx, user, GoogleConnectionUpsert{
		GoogleEmail:           "person@gmail.test",
		GoogleSubject:         "subject-1",
		EncryptedRefreshToken: "ciphertext",
	})
	if err != nil {
		t.Fatal(err)
	}
	calendar := mustCalendar(t, db, ctx, user, connection.ID, "primary")
	start := time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)
	event := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "abc", StartAt: start, EndAt: start.Add(time.Hour),
	})
	if err := db.SaveGoogleCalendarSync(ctx, GoogleCalendarSync{
		UserID: user, ConnectionID: connection.ID, SyncToken: "list-cursor",
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.DeleteGoogleConnection(ctx, user, connection.ID); err != nil {
		t.Fatal(err)
	}
	calendars, err := db.ListCalendars(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if len(calendars) != 0 {
		t.Fatalf("calendars survived the disconnect: %+v", calendars)
	}
	if _, err := db.CalendarEvent(ctx, user, event.ID); !IsNotFound(err) {
		t.Fatalf("event survived the disconnect: err=%v", err)
	}
	state, err := db.GetGoogleCalendarSync(ctx, user, connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.SyncToken != "" {
		t.Fatalf("list cursor survived the disconnect: %q", state.SyncToken)
	}
}

// A reader has one second calendar. Choosing another moves the mark rather
// than adding a second one, and nobody can set or read it for somebody else.
func TestCalendarCopyTargetIsOnePerUser(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "copy-target@example.test")
	other := mustUser(t, db, ctx, "copy-target-other@example.test")
	work := mustCalendar(t, db, ctx, user, 1, "work")
	family := mustCalendar(t, db, ctx, user, 1, "family")
	theirs := mustCalendar(t, db, ctx, other, 1, "theirs")

	if _, err := db.CopyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("copy target before one is chosen: err=%v, want not found", err)
	}
	if err := db.SetCalendarCopyTarget(ctx, user, work.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCalendarCopyTarget(ctx, user, family.ID, true); err != nil {
		t.Fatal(err)
	}
	target, err := db.CopyTargetCalendar(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	if target.ID != family.ID || !target.CopyTarget {
		t.Fatalf("copy target = %+v, want the calendar chosen last", target)
	}
	if reread, err := db.Calendar(ctx, user, work.ID); err != nil || reread.CopyTarget {
		t.Fatalf("previous copy target = %+v err=%v, want the mark moved off it", reread, err)
	}

	if err := db.SetCalendarCopyTarget(ctx, other, family.ID, false); !IsNotFound(err) {
		t.Fatalf("clearing another tenant's copy target: err=%v, want not found", err)
	}
	if err := db.SetCalendarCopyTarget(ctx, user, theirs.ID, true); !IsNotFound(err) {
		t.Fatalf("choosing another tenant's calendar: err=%v, want not found", err)
	}
	if _, err := db.CopyTargetCalendar(ctx, other); !IsNotFound(err) {
		t.Fatalf("other tenant's copy target: err=%v, want not found", err)
	}

	if err := db.SetCalendarCopyTarget(ctx, user, family.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CopyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("copy target after clearing: err=%v, want not found", err)
	}
}

// The copies of an event are the rows sharing its key at its start: an
// occurrence of the same series on another day, a copy moved away at Google,
// and another tenant's row under the same key are none of them.
func TestListCalendarEventCopiesMatchesKeyAndStart(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "copies@example.test")
	other := mustUser(t, db, ctx, "copies-other@example.test")
	work := mustCalendar(t, db, ctx, user, 1, "work")
	family := mustCalendar(t, db, ctx, user, 1, "family")
	theirs := mustCalendar(t, db, ctx, other, 1, "family")
	start := time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)

	primary := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "p1", Summary: "Weekly",
		StartAt: start, EndAt: start.Add(time.Hour), LinkKey: "k1", LinkPrimary: true,
	})
	copied := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: family.ID, ExternalID: "c1", Summary: "Weekly",
		StartAt: start, EndAt: start.Add(time.Hour), LinkKey: "k1",
	})
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: family.ID, ExternalID: "c2", Summary: "Weekly, next week",
		StartAt: start.AddDate(0, 0, 7), EndAt: start.AddDate(0, 0, 7).Add(time.Hour), LinkKey: "k1",
	})
	mustEvent(t, db, ctx, other, CalendarEvent{
		CalendarID: theirs.ID, ExternalID: "x1", Summary: "Not yours",
		StartAt: start, EndAt: start.Add(time.Hour), LinkKey: "k1",
	})

	copies, err := db.ListCalendarEventCopies(ctx, user, primary)
	if err != nil {
		t.Fatal(err)
	}
	if len(copies) != 1 || copies[0].ID != copied.ID || copies[0].LinkPrimary {
		t.Fatalf("copies = %+v, want only the same-day copy", copies)
	}
	back, err := db.ListCalendarEventCopies(ctx, user, copied)
	if err != nil {
		t.Fatal(err)
	}
	if len(back) != 1 || back[0].ID != primary.ID || !back[0].LinkPrimary {
		t.Fatalf("copies of the copy = %+v, want the primary", back)
	}
	// An event duplicated at Google in the same calendar carries the private
	// link along; it is not a copy of the event it was duplicated from.
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "p1-dup", Summary: "Weekly (duplicate)",
		StartAt: start, EndAt: start.Add(time.Hour), LinkKey: "k1", LinkPrimary: true,
	})
	if again, err := db.ListCalendarEventCopies(ctx, user, primary); err != nil || len(again) != 1 || again[0].ID != copied.ID {
		t.Fatalf("copies beside a same-calendar duplicate = %+v err=%v, want only the copy", again, err)
	}
	plain := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "plain", StartAt: start, EndAt: start.Add(time.Hour),
	})
	if none, err := db.ListCalendarEventCopies(ctx, user, plain); err != nil || len(none) != 0 {
		t.Fatalf("copies of an unlinked event = %+v err=%v, want none", none, err)
	}

	linked, err := db.ListLinkedCalendarEventsInRange(ctx, other, start.Add(-time.Hour), start.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(linked) != 1 || linked[0].ExternalID != "x1" {
		t.Fatalf("other tenant's linked events = %+v, want only their own", linked)
	}
}

// Hiding a calendar from the calendar view also switches it off and takes the
// second-calendar mark off it, and showing it again does not bring either
// back by itself.
func TestSetCalendarListedClearsVisibilityAndCopyTarget(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "calendar-listed@example.test")
	other := mustUser(t, db, ctx, "calendar-listed-other@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "primary")
	if !calendar.Listed {
		t.Fatal("a new calendar is not listed")
	}
	if err := db.SetCalendarCopyTarget(ctx, user, calendar.ID, true); err != nil {
		t.Fatal(err)
	}

	if err := db.SetCalendarListed(ctx, other, calendar.ID, false); !IsNotFound(err) {
		t.Fatalf("cross-tenant hide err = %v, want not found", err)
	}
	if err := db.SetCalendarListed(ctx, user, calendar.ID, false); err != nil {
		t.Fatal(err)
	}
	hidden, err := db.Calendar(ctx, user, calendar.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hidden.Listed || hidden.Selected || hidden.CopyTarget {
		t.Fatalf("calendar = %+v, want it hidden, switched off and no longer the second calendar", hidden)
	}
	if _, err := db.CopyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("copy target err = %v, want none left", err)
	}
	// The store itself refuses to switch a hidden calendar on or make it the
	// second calendar, so a hide racing either cannot leave it set.
	if err := db.SetCalendarSelected(ctx, user, calendar.ID, true); !errors.Is(err, ErrCalendarHidden) {
		t.Fatalf("select hidden err = %v, want ErrCalendarHidden", err)
	}
	if err := db.SetCalendarCopyTarget(ctx, user, calendar.ID, true); !errors.Is(err, ErrCalendarHidden) {
		t.Fatalf("copy target hidden err = %v, want ErrCalendarHidden", err)
	}
	if err := db.SetCalendarSelected(ctx, other, calendar.ID, true); !IsNotFound(err) {
		t.Fatalf("cross-tenant select err = %v, want not found", err)
	}

	if err := db.SetCalendarListed(ctx, user, calendar.ID, true); err != nil {
		t.Fatal(err)
	}
	shown, err := db.Calendar(ctx, user, calendar.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !shown.Listed || shown.Selected || shown.CopyTarget {
		t.Fatalf("calendar = %+v, want it listed again and still switched off", shown)
	}
}

// A reader has one busy calendar beside the second calendar, never the same
// calendar for both: choosing a calendar for one role takes the other off it.
// The placeholder title is stored per calendar, scoped like everything else,
// and reads back as the default when empty.
func TestCalendarBusyTargetIsOnePerUserAndApartFromTheCopyTarget(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "busy-target@example.test")
	other := mustUser(t, db, ctx, "busy-target-other@example.test")
	work := mustCalendar(t, db, ctx, user, 1, "work")
	family := mustCalendar(t, db, ctx, user, 1, "family")
	theirs := mustCalendar(t, db, ctx, other, 1, "theirs")

	if _, err := db.BusyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("busy target before one is chosen: err=%v", err)
	}
	if err := db.SetCalendarCopyTarget(ctx, user, family.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCalendarBusyTarget(ctx, user, work.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCalendarBusyTarget(ctx, user, family.ID, true); err != nil {
		t.Fatal(err)
	}
	busy, err := db.BusyTargetCalendar(ctx, user)
	if err != nil || busy.ID != family.ID || busy.CopyTarget {
		t.Fatalf("busy target = %+v err=%v, want family and no longer the second calendar", busy, err)
	}
	if _, err := db.CopyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("second calendar survived becoming the busy one: err=%v", err)
	}
	if reread, _ := db.Calendar(ctx, user, work.ID); reread.BusyTarget {
		t.Fatal("previous busy target kept its mark")
	}
	if err := db.SetCalendarCopyTarget(ctx, user, family.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BusyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("busy calendar survived becoming the second one: err=%v", err)
	}

	if busy.PlaceholderTitle() != DefaultBusyLabel {
		t.Fatalf("default title = %q", busy.PlaceholderTitle())
	}
	if err := db.SetCalendarBusyLabel(ctx, user, work.ID, "  Away  "); err != nil {
		t.Fatal(err)
	}
	if reread, _ := db.Calendar(ctx, user, work.ID); reread.BusyLabel != "Away" || reread.PlaceholderTitle() != "Away" {
		t.Fatalf("label = %q", reread.BusyLabel)
	}

	if err := db.SetCalendarBusyTarget(ctx, user, theirs.ID, true); !IsNotFound(err) {
		t.Fatalf("choosing another tenant's calendar: err=%v", err)
	}
	if err := db.SetCalendarBusyLabel(ctx, other, work.ID, "x"); !IsNotFound(err) {
		t.Fatalf("labelling another tenant's calendar: err=%v", err)
	}
	if err := db.SetCalendarBusyTarget(ctx, user, work.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BusyTargetCalendar(ctx, other); !IsNotFound(err) {
		t.Fatalf("other tenant's busy target: err=%v", err)
	}
	if err := db.SetCalendarListed(ctx, user, work.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BusyTargetCalendar(ctx, user); !IsNotFound(err) {
		t.Fatalf("hidden calendar kept the busy mark: err=%v", err)
	}
	if err := db.SetCalendarBusyTarget(ctx, user, work.ID, true); !errors.Is(err, ErrCalendarHidden) {
		t.Fatalf("busy target hidden err = %v, want ErrCalendarHidden", err)
	}
}

// A placeholder's role is stored with it, and only on a linked row.
func TestUpsertCalendarEventStoresThePlaceholderRole(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "busy-event@example.test")
	calendar := mustCalendar(t, db, ctx, user, 1, "busy")
	start := time.Date(2026, 10, 12, 9, 0, 0, 0, time.UTC)
	masked := mustEvent(t, db, ctx, user, CalendarEvent{CalendarID: calendar.ID, ExternalID: "m", Summary: "Busy",
		StartAt: start, EndAt: start.Add(time.Hour), LinkKey: "k", LinkMasked: true})
	if !masked.LinkMasked {
		t.Fatalf("placeholder role lost: %+v", masked)
	}
	unlinked := mustEvent(t, db, ctx, user, CalendarEvent{CalendarID: calendar.ID, ExternalID: "u", Summary: "x",
		StartAt: start, EndAt: start.Add(time.Hour), LinkMasked: true})
	if unlinked.LinkMasked {
		t.Fatal("an unlinked event was stored as a placeholder")
	}
}

// An event's travel blocks are the rows of its key with a travel role that
// touch it, in any calendar; a block of another occurrence, one moved away and
// another tenant's are not. They are never copies of anything.
func TestListCalendarEventTravelMatchesKeyAndTouch(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "travel@example.test")
	other := mustUser(t, db, ctx, "travel-other@example.test")
	work := mustCalendar(t, db, ctx, user, 1, "work")
	family := mustCalendar(t, db, ctx, user, 1, "family")
	theirs := mustCalendar(t, db, ctx, other, 1, "work")
	start := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)
	end := start.Add(90 * time.Minute)

	event := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "e1", Summary: "Visit",
		StartAt: start, EndAt: end, LinkKey: "k1", LinkPrimary: true,
	})
	copied := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: family.ID, ExternalID: "c1", Summary: "Visit",
		StartAt: start, EndAt: end, LinkKey: "k1",
	})
	before := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "t1", Summary: "Anfahrt: Visit",
		StartAt: start.Add(-45 * time.Minute), EndAt: start, LinkKey: "k1", LinkTravel: CalendarTravelBefore,
	})
	after := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "t2", Summary: "Abfahrt: Visit",
		StartAt: end, EndAt: end.Add(30 * time.Minute), LinkKey: "k1", LinkTravel: CalendarTravelAfter,
	})
	if before.LinkTravel != CalendarTravelBefore || after.LinkTravel != CalendarTravelAfter {
		t.Fatalf("stored roles = %q/%q", before.LinkTravel, after.LinkTravel)
	}
	// Moved away at the provider: no longer this event's journey.
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "t3", StartAt: start.Add(-3 * time.Hour), EndAt: start.Add(-2 * time.Hour),
		LinkKey: "k1", LinkTravel: CalendarTravelBefore,
	})
	mustEvent(t, db, ctx, other, CalendarEvent{
		CalendarID: theirs.ID, ExternalID: "x1", StartAt: start.Add(-time.Hour), EndAt: start,
		LinkKey: "k1", LinkTravel: CalendarTravelBefore,
	})

	for _, through := range []CalendarEvent{event, copied} {
		travel, err := db.ListCalendarEventTravel(ctx, user, through)
		if err != nil {
			t.Fatal(err)
		}
		if len(travel) != 2 || travel[0].ID != before.ID || travel[1].ID != after.ID {
			t.Fatalf("travel through %s = %+v, want the two touching blocks", through.ExternalID, travel)
		}
	}
	if none, err := db.ListCalendarEventTravel(ctx, user, before); err != nil || len(none) != 0 {
		t.Fatalf("travel of a travel block = %+v err=%v, want none", none, err)
	}
	// The journey back starts at the event's end, which is where a
	// back-to-back occurrence would start: it is never taken for a copy.
	if copies, err := db.ListCalendarEventCopies(ctx, user, CalendarEvent{
		ID: 999, CalendarID: family.ID, LinkKey: "k1", StartAt: end,
	}); err != nil || len(copies) != 0 {
		t.Fatalf("copies at the journey's start = %+v err=%v, want none", copies, err)
	}
	// Nor does a block have copies of its own: the copy of a back-to-back
	// occurrence starts where the journey back does, under the same key.
	mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: family.ID, ExternalID: "c2", Summary: "Visit",
		StartAt: end, EndAt: end.Add(90 * time.Minute), LinkKey: "k1",
	})
	if copies, err := db.ListCalendarEventCopies(ctx, user, after); err != nil || len(copies) != 0 {
		t.Fatalf("copies of the journey back = %+v err=%v, want none", copies, err)
	}
	// An unlinked row cannot claim a travel role.
	plain := mustEvent(t, db, ctx, user, CalendarEvent{
		CalendarID: work.ID, ExternalID: "plain", StartAt: start, EndAt: end, LinkTravel: CalendarTravelBefore,
	})
	if plain.LinkTravel != "" {
		t.Fatalf("unlinked row stored travel role %q", plain.LinkTravel)
	}
}

// A provider's text is whatever somebody typed into an invitation. Cutting it
// inside a character, or passing a NUL on, made PostgreSQL refuse the row and
// the sync behind it stop.
func TestUpsertCalendarEventStoresAnyText(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "text@example.test")
	calendar := mustCalendar(t, db, ctx, userID, 1, "primary")
	start := time.Date(2026, 8, 17, 9, 0, 0, 0, time.UTC)
	for name, text := range map[string]string{
		"umlauts across every limit": "x" + strings.Repeat("ü", 20000),
		"emoji across every limit":   "xy" + strings.Repeat("😀", 10000),
		"nul":                        "a\x00b",
		"broken bytes":               "gr\xfc\xdfe",
	} {
		t.Run(name, func(t *testing.T) {
			stored := mustEvent(t, db, ctx, userID, CalendarEvent{
				CalendarID: calendar.ID, ExternalID: "event-" + name, ICalUID: text, ETag: text,
				Status: "confirmed", Summary: text, Description: text, Location: text,
				OrganizerEmail: text, OrganizerName: text, StartAt: start, EndAt: start.Add(time.Hour),
				Attendees: []CalendarAttendee{{Email: "guest@example.test", Name: text}},
			})
			for field, value := range map[string]string{"summary": stored.Summary, "description": stored.Description, "location": stored.Location} {
				if value == "" || !utf8.ValidString(value) || strings.Contains(value, "\x00") {
					t.Fatalf("%s = %q", field, value[:min(len(value), 20)])
				}
			}
		})
	}
}

// The notes are written back whole when an event is edited, so the longest
// notes Google keeps have to come out of the mirror unshortened.
func TestUpsertCalendarEventKeepsTheLongestNotesGoogleAllows(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "notes@example.test")
	calendar := mustCalendar(t, db, ctx, userID, 1, "primary")
	notes := strings.Repeat("€", 8192)
	stored := mustEvent(t, db, ctx, userID, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "long", Status: "confirmed", Description: notes,
		StartAt: time.Unix(1000, 0), EndAt: time.Unix(2000, 0),
	})
	if stored.Description != notes {
		t.Fatalf("notes shortened to %d bytes, want %d", len(stored.Description), len(notes))
	}
}

// Google ids go up to 1024 characters. A row stored under a shortened one is
// never found again under the id Google uses for it.
func TestLongProviderIDsAreFoundAgain(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "ids@example.test")
	calendar := mustCalendar(t, db, ctx, userID, 1, strings.Repeat("c", 700))
	id := strings.Repeat("e", 900)
	link := "https://calendar.example.test/event?eid=" + strings.Repeat("e", 1300)
	if event := mustEvent(t, db, ctx, userID, CalendarEvent{
		CalendarID: calendar.ID, ExternalID: id, ICalUID: id, Status: "confirmed", HTMLLink: link,
		StartAt: time.Unix(1000, 0), EndAt: time.Unix(2000, 0),
	}); event.HTMLLink != link {
		t.Fatalf("link was cut to %d bytes", len(event.HTMLLink))
	}
	if _, err := db.CalendarEventByExternalID(ctx, userID, calendar.ID, id); err != nil {
		t.Fatalf("event by its id: %v", err)
	}
	if events, err := db.ListCalendarEventsByICalUID(ctx, userID, []string{id}, nil); err != nil || len(events) != 1 {
		t.Fatalf("events by uid = %d, err = %v", len(events), err)
	}
	if removed, err := db.DeleteCalendarEventByExternalID(ctx, userID, calendar.ID, id); err != nil || !removed {
		t.Fatalf("removed = %v, err = %v", removed, err)
	}
}

func TestCreateContactStoresAnyText(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "contact@example.test")
	for i, text := range []string{"x" + strings.Repeat("ü", 9000), "a\x00b", "gr\xfc\xdfe"} {
		contact, err := db.CreateContact(ctx, userID, Contact{
			DisplayName: text, Notes: text,
			Emails:    []ContactEmail{{Label: text, Email: "a@example.test"}, {Label: "x", Email: text + "@example.test"}},
			Phones:    []ContactPhone{{Label: text, Number: text}},
			Addresses: []ContactAddress{{Label: text, Street: text, Locality: text}},
			URLs:      []ContactURL{{Label: text, URL: text}},
		})
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		if !utf8.ValidString(contact.DisplayName) || len(contact.Phones) != 1 {
			t.Fatalf("case %d: contact = %+v", i, contact)
		}
	}
}

// The name of a contact without one is its address, cleaned like the rest.
func TestCreateContactIsNamedByWhatIsStored(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "named@example.test")
	for _, c := range []Contact{
		{Emails: []ContactEmail{{Email: "m\xfcller@example.test"}}},
		{DisplayName: "\x00 ", Emails: []ContactEmail{{Email: "müller@example.test"}}},
	} {
		if contact, err := db.CreateContact(ctx, userID, c); err != nil || contact.DisplayName != "müller@example.test" {
			t.Errorf("name = %q, err = %v", contact.DisplayName, err)
		}
	}
	id := "people/" + strings.Repeat("c", 400)
	if _, err := db.CreateContact(ctx, userID, Contact{
		DisplayName: "Long id", Source: ContactSourceGoogle, GoogleConnectionID: 1, ExternalID: id,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetContactByGoogleResourceForUser(ctx, userID, 1, id); err != nil {
		t.Errorf("contact by its id: %v", err)
	}
}

// A detail with nothing in it is not stored, so it cannot be the primary one.
func TestCreateContactKeepsAPrimaryAndWholeLinks(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "primary@example.test")
	link := "https://example.test/?signature=" + strings.Repeat("s", 3000)
	c, err := db.CreateContact(ctx, userID, Contact{
		Emails:    []ContactEmail{{Email: "\x00", IsPrimary: true}, {Email: "a@example.test"}},
		Phones:    []ContactPhone{{Number: "\x00", IsPrimary: true}, {Number: "555-0100"}},
		Addresses: []ContactAddress{{Street: "\x00", IsPrimary: true}, {Street: "Street 1"}},
		URLs:      []ContactURL{{URL: "\x00", IsPrimary: true}, {URL: link}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if c, err = db.GetContactForUser(ctx, userID, c.ID); err != nil {
		t.Fatal(err)
	}
	if len(c.Emails) != 1 || len(c.Phones) != 1 || len(c.Addresses) != 1 || len(c.URLs) != 1 {
		t.Fatalf("stored %d emails, %d phones, %d addresses, %d links", len(c.Emails), len(c.Phones), len(c.Addresses), len(c.URLs))
	}
	if !c.Emails[0].IsPrimary || !c.Phones[0].IsPrimary || !c.Addresses[0].IsPrimary || !c.URLs[0].IsPrimary {
		t.Errorf("a list has no primary: %+v", c)
	}
	if c.URLs[0].URL != link || c.DisplayName != "a@example.test" {
		t.Errorf("name %q, link of %d bytes", c.DisplayName, len(c.URLs[0].URL))
	}
}

func TestTrimLimitLeavesNoSpaceAround(t *testing.T) {
	for value, want := range map[string]string{"\x00 a": "a", "abc def": "abc", " \x00 ": "", "aüüüü": "aü"} {
		if got := trimLimit(value, 4); got != want {
			t.Errorf("trimLimit(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestFinishSyncRunStoresAnyErrorText(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "run@example.test")
	account, err := db.CreateMailAccount(ctx, MailAccount{UserID: userID, Email: "run@example.test", Host: "imap.example.test", Port: 993, Username: "run", EncryptedPassword: "x", UseTLS: true, Mailbox: "INBOX"})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"x" + strings.Repeat("ü", 900), "Ung\xfcltig\x00"} {
		run, err := db.CreateSyncRun(ctx, userID, account.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.FinishSyncRun(ctx, userID, run.ID, "failed", SyncProgress{}, text); err != nil {
			t.Fatalf("finish: %v", err)
		}
	}
}

// A second import of a calendar file finds what the first one entered, in the
// reader's own calendar and nowhere else.
func TestSameCalendarEventMatchesOneCalendarOfOneUser(t *testing.T) {
	db, ctx := openCalendarStore(t)
	user := mustUser(t, db, ctx, "same@example.test")
	other := mustUser(t, db, ctx, "same-other@example.test")
	mine := mustCalendar(t, db, ctx, user, 1, "primary")
	second := mustCalendar(t, db, ctx, user, 1, "second")
	theirs := mustCalendar(t, db, ctx, other, 1, "primary")
	start := time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC)
	event := CalendarEvent{
		CalendarID: mine.ID, ExternalID: "e1", Summary: "Restabfall", Location: "Hof",
		StartAt: start, EndAt: start.AddDate(0, 0, 1), AllDay: true,
	}
	stored := mustEvent(t, db, ctx, user, event)

	if found, err := db.SameCalendarEvent(ctx, user, mine.ID, event); err != nil || found.ID != stored.ID {
		t.Fatalf("found = %d, err = %v, want %d", found.ID, err, stored.ID)
	}
	for name, ask := range map[string]struct{ userID, calendarID int64 }{
		"another calendar":        {user, second.ID},
		"another user":            {other, mine.ID},
		"another user's calendar": {user, theirs.ID},
		"another user's own":      {other, theirs.ID},
	} {
		if _, err := db.SameCalendarEvent(ctx, ask.userID, ask.calendarID, event); !IsNotFound(err) {
			t.Errorf("%s: err = %v, want not found", name, err)
		}
	}

	// A cancelled event is not in the calendar any more, and a placeholder
	// stands for an event in another one.
	cancelled := event
	cancelled.CalendarID, cancelled.ExternalID, cancelled.Status = second.ID, "e2", CalendarEventStatusCancelled
	mustEvent(t, db, ctx, user, cancelled)
	placeholder := event
	placeholder.CalendarID, placeholder.ExternalID = second.ID, "e3"
	placeholder.LinkKey, placeholder.LinkMasked = "key", true
	mustEvent(t, db, ctx, user, placeholder)
	if found, err := db.SameCalendarEvent(ctx, user, second.ID, event); !IsNotFound(err) {
		t.Fatalf("found = %+v, err = %v, want not found", found, err)
	}
}

// A file may ask about hundreds of events at once. A series the calendar holds
// answers with a few occurrences all the same, those asked about first.
func TestListCalendarEventsByICalUIDBoundsTheRowsOfASeries(t *testing.T) {
	db, ctx := openCalendarStore(t)
	userID := mustUser(t, db, ctx, "series@example.test")
	calendar := mustCalendar(t, db, ctx, userID, 1, "primary")
	first := time.Date(2020, 1, 6, 9, 0, 0, 0, time.UTC)
	starts := []time.Time{}
	for i := range 2 * maxRowsPerICalUID {
		start := first.AddDate(0, 0, 7*i)
		mustEvent(t, db, ctx, userID, CalendarEvent{
			CalendarID: calendar.ID, ExternalID: "e" + strconv.Itoa(i), ICalUID: "series", StartAt: start, EndAt: start.Add(time.Hour),
		})
		starts = append(starts, start.AddDate(50, 0, 0))
	}
	last := first.AddDate(0, 0, 7*(2*maxRowsPerICalUID-1))
	events, err := db.ListCalendarEventsByICalUID(ctx, userID, []string{"series"}, append(starts, last))
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != maxRowsPerICalUID || !events[len(events)-1].StartAt.Equal(last) {
		t.Fatalf("%d rows, the last at %v", len(events), events[len(events)-1].StartAt)
	}
}
