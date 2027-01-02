package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"rolltop/backend/store"
)

func openCalendarFile(t *testing.T, env *googleTestEnv, user store.User, file string) apiMessageCalendar {
	t.Helper()
	response := env.send(t, user, http.MethodPost, "/api/calendar/file", []byte(file))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var payload apiMessageCalendar
	if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestCalendarFileShowsItsEventsAndTheCalendarsHoldingThem(t *testing.T) {
	env := newGoogleTestEnv(t)
	withCalendarSync(t, env, &fakeCalendarAPI{}, true)
	connection := env.connect(t, env.owner)
	calendar := storedCalendar(t, env, env.owner, connection.ID, store.CalendarAccessRoleOwner)
	start := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC)
	if _, err := env.db.UpsertCalendarEvent(context.Background(), env.owner.ID, store.CalendarEvent{
		CalendarID: calendar.ID, ExternalID: "held", ETag: "etag", ICalUID: "outlook-uid-1",
		Summary: "Abstimmung Projekt", StartAt: start, EndAt: start.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	payload := openCalendarFile(t, env, env.owner, outlookCalendar)
	if payload.Method != "REQUEST" || len(payload.Events) != 1 || payload.More {
		t.Fatalf("payload = %+v", payload)
	}
	event := payload.Events[0]
	if event.Summary != "Abstimmung Projekt" || event.StartAt != "2026-11-24T13:00:00Z" {
		t.Fatalf("event = %+v", event)
	}
	if len(event.InCalendars) != 1 || event.InCalendars[0].CalendarID != calendar.ID {
		t.Fatalf("in calendars = %+v", event.InCalendars)
	}
	if !payload.CanAdd {
		t.Fatal("a writable calendar was not offered")
	}
	// Without the message there is no account to answer from.
	if event.CanReply {
		t.Fatal("an opened file offered an answer by mail")
	}

	// The same file opened by another tenant says nothing about the owner's
	// calendars.
	other := openCalendarFile(t, env, env.other, outlookCalendar)
	if len(other.Events) != 1 || len(other.Events[0].InCalendars) != 0 || other.CanAdd {
		t.Fatalf("another user's answer = %+v", other)
	}
}

// A series is one row per occurrence, and a long one must not keep the other
// events of the file from being found.
func TestCalendarFileFindsAnEventBesideALongSeries(t *testing.T) {
	env := newGoogleTestEnv(t)
	withCalendarSync(t, env, &fakeCalendarAPI{}, true)
	connection := env.connect(t, env.owner)
	calendar := storedCalendar(t, env, env.owner, connection.ID, store.CalendarAccessRoleOwner)
	ctx := context.Background()
	hold := func(externalID, uid string, start time.Time) {
		if _, err := env.db.UpsertCalendarEvent(ctx, env.owner.ID, store.CalendarEvent{
			CalendarID: calendar.ID, ExternalID: externalID, ETag: "etag", ICalUID: uid,
			Summary: uid, StartAt: start, EndAt: start.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}
	first := time.Now().UTC().AddDate(-1, 0, 0).Truncate(time.Hour)
	for i := 0; i < 510; i++ {
		hold(fmt.Sprintf("daily-%d", i), "daily", first.AddDate(0, 0, i))
	}
	late := first.AddDate(0, 0, 600)
	hold("late", "late", late)
	event := func(uid string, start time.Time) string {
		return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART:" + start.Format("20060102T150405Z") + "\r\nEND:VEVENT\r\n"
	}
	occurrence := first.AddDate(0, 0, 3)
	file := "BEGIN:VCALENDAR\r\n" + event("daily", occurrence) + event("late", late) + "END:VCALENDAR\r\n"

	payload := openCalendarFile(t, env, env.owner, file)
	if len(payload.Events) != 2 || len(payload.Events[0].InCalendars) != 1 || len(payload.Events[1].InCalendars) != 1 {
		t.Fatalf("payload = %+v", payload)
	}
	// The occurrence the file names, not the first or the next one.
	if got := payload.Events[0].InCalendars[0].StartAt; got != occurrence.Format(time.RFC3339) {
		t.Fatalf("occurrence = %s", got)
	}

	// A calendar the reader hid is not where they would look for the event.
	if err := env.db.SetCalendarListed(ctx, env.owner.ID, calendar.ID, false); err != nil {
		t.Fatal(err)
	}
	payload = openCalendarFile(t, env, env.owner, file)
	if len(payload.Events[1].InCalendars) != 0 {
		t.Fatalf("a hidden calendar was named: %+v", payload.Events[1].InCalendars)
	}
}

func TestCalendarFileReadsEveryCalendarObject(t *testing.T) {
	env := newGoogleTestEnv(t)
	object := func(uid string) string {
		return "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART:20261124T080000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	payload := openCalendarFile(t, env, env.owner, object("a")+object("b")+object("c"))
	if len(payload.Events) != 3 || payload.Events[2].UID != "c" || payload.More {
		t.Fatalf("payload = %+v", payload)
	}
}

func TestCalendarFileReadsLatin1AndSaysWhenItHoldsMore(t *testing.T) {
	env := newGoogleTestEnv(t)
	var file strings.Builder
	file.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n")
	for i := 0; i < 501; i++ {
		file.WriteString("BEGIN:VEVENT\r\nSUMMARY:Fr\xfchst\xfcck\r\nDTSTART:20261124T080000Z\r\nEND:VEVENT\r\n")
	}
	file.WriteString("END:VCALENDAR\r\n")
	payload := openCalendarFile(t, env, env.owner, file.String())
	if len(payload.Events) != 500 || !payload.More {
		t.Fatalf("events = %d, more = %v", len(payload.Events), payload.More)
	}
	if payload.Events[0].Summary != "Frühstück" {
		t.Fatalf("summary = %q", payload.Events[0].Summary)
	}
}

// A year of bin collections is more than a mail's card would read, and all of it
// is what the reader opened the file for.
func TestCalendarFileReadsAYearOfEvents(t *testing.T) {
	env := newGoogleTestEnv(t)
	var file strings.Builder
	file.WriteString("BEGIN:VCALENDAR\r\nMETHOD:PUBLISH\r\n")
	day := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 134; i++ {
		fmt.Fprintf(&file, "BEGIN:VEVENT\r\nUID:%d\r\nSUMMARY:Leerung\r\nDTSTART;VALUE=DATE:%s\r\nDTEND;VALUE=DATE:%s\r\nEND:VEVENT\r\n",
			i, day.AddDate(0, 0, i).Format("20060102"), day.AddDate(0, 0, i+1).Format("20060102"))
	}
	file.WriteString("END:VCALENDAR\r\n")
	payload := openCalendarFile(t, env, env.owner, file.String())
	if len(payload.Events) != 134 || payload.More {
		t.Fatalf("events = %d, more = %v", len(payload.Events), payload.More)
	}
	if last := payload.Events[133]; !last.AllDay || last.StartAt != "2027-05-03T00:00:00Z" {
		t.Fatalf("last event = %+v", last)
	}
}

func TestCalendarFileRefusals(t *testing.T) {
	env := newGoogleTestEnv(t)
	for name, tc := range map[string]struct {
		method string
		body   []byte
		want   int
	}{
		"not a calendar": {http.MethodPost, []byte("%PDF-1.7"), http.StatusUnprocessableEntity},
		"too large":      {http.MethodPost, bytes.Repeat([]byte("a"), maxCalendarFileBytes+1), http.StatusRequestEntityTooLarge},
		"read":           {http.MethodGet, nil, http.StatusMethodNotAllowed},
	} {
		if response := env.send(t, env.owner, tc.method, "/api/calendar/file", tc.body); response.Code != tc.want {
			t.Errorf("%s: status=%d body=%s", name, response.Code, response.Body.String())
		}
	}
	request := env.request(t, env.owner, http.MethodPost, "/api/calendar/file", []byte(outlookCalendar))
	request.Header.Del("X-CSRF-Token")
	response := httptest.NewRecorder()
	env.server.handleAPI(response, request)
	if response.Code != http.StatusForbidden {
		t.Errorf("without a CSRF token: status=%d", response.Code)
	}
}
