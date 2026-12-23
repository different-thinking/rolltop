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

func TestCalendarFileReadsLatin1AndSaysWhenItHoldsMore(t *testing.T) {
	env := newGoogleTestEnv(t)
	var file strings.Builder
	file.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\n")
	for i := 0; i < 26; i++ {
		file.WriteString("BEGIN:VEVENT\r\nSUMMARY:Fr\xfchst\xfcck\r\nDTSTART:20261124T080000Z\r\nEND:VEVENT\r\n")
	}
	file.WriteString("END:VCALENDAR\r\n")
	payload := openCalendarFile(t, env, env.owner, file.String())
	if len(payload.Events) != 25 || !payload.More {
		t.Fatalf("events = %d, more = %v", len(payload.Events), payload.More)
	}
	if payload.Events[0].Summary != "Frühstück" {
		t.Fatalf("summary = %q", payload.Events[0].Summary)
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
