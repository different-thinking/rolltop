// File overview: Authenticated, cursor-based feed of calendar reminders that
// came due, for a browser without Web Push and for native clients.

package web

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"rolltop/backend/store"
)

type apiCalendarReminderNotification struct {
	ID            int64  `json:"id"`
	EventID       int64  `json:"event_id"`
	CalendarID    int64  `json:"calendar_id"`
	Summary       string `json:"summary"`
	Location      string `json:"location"`
	StartAt       string `json:"start_at"`
	EndAt         string `json:"end_at"`
	AllDay        bool   `json:"all_day"`
	MinutesBefore int    `json:"minutes_before"`
	DueAt         string `json:"due_at"`
	// URL opens the week of the event; Title and Body are what a client that
	// does not render the fields itself shows.
	URL   string `json:"url"`
	Title string `json:"title"`
	Body  string `json:"body"`
}

type apiCalendarReminderNotificationsResponse struct {
	UserID    int64                             `json:"user_id"`
	Count     int                               `json:"count"`
	Cursor    int64                             `json:"cursor"`
	Reminders []apiCalendarReminderNotification `json:"reminders"`
}

func (s *Server) apiCalendarReminderNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	rawAfter := strings.TrimSpace(r.URL.Query().Get("after"))
	rawSince := strings.TrimSpace(r.URL.Query().Get("since"))
	var after int64
	switch {
	case rawAfter != "":
		parsed, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || parsed < 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid notification cursor")
			return
		}
		after = parsed
	case rawSince != "":
		// A client without a cursor that knows from when it is responsible
		// starts there instead of at the high-water mark, and is handed what
		// was recorded since as a page like any other. A client that asks
		// for this has to filter what is stale itself: the reminders are
		// delivered however long ago they came due.
		since, err := time.Parse(time.RFC3339, rawSince)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid notification start time")
			return
		}
		cursor, err := s.store.CalendarReminderCursorSince(r.Context(), cu.User.ID, since)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		after = cursor
	default:
		cursor, err := s.store.LatestCalendarReminderEventID(r.Context(), cu.User.ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		writeJSON(w, apiCalendarReminderNotificationsResponse{
			UserID: cu.User.ID, Cursor: cursor, Reminders: []apiCalendarReminderNotification{},
		})
		return
	}
	events, count, cursor, err := s.store.CalendarReminderEventsAfter(r.Context(), cu.User.ID, after, calendarReminderPushLimit)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// The page is the oldest reminders past the cursor. When it does not
	// reach the high-water mark, the cursor handed back is the last reminder
	// on it, so a client that continues from there is handed the rest rather
	// than skipping them.
	if count > len(events) && len(events) > 0 {
		cursor = events[len(events)-1].ID
	}
	writeJSON(w, apiCalendarReminderNotificationsResponse{
		UserID: cu.User.ID, Count: count, Cursor: cursor, Reminders: presentCalendarReminderNotifications(events),
	})
}

func presentCalendarReminderNotifications(events []store.CalendarReminderEvent) []apiCalendarReminderNotification {
	out := make([]apiCalendarReminderNotification, 0, len(events))
	for _, event := range events {
		rendered := calendarReminderWebPushNotification(event)
		out = append(out, apiCalendarReminderNotification{
			ID: event.ID, EventID: event.EventID, CalendarID: event.CalendarID,
			Summary: event.Summary, Location: event.Location,
			StartAt: timeString(event.StartAt), EndAt: timeString(event.EndAt), AllDay: event.AllDay,
			MinutesBefore: event.MinutesBefore, DueAt: timeString(event.DueAt),
			URL: rendered.URL, Title: rendered.Title, Body: rendered.Body,
		})
	}
	return out
}
