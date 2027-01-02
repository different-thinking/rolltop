// File overview: Entering every event of an opened calendar file into one
// calendar (CalendarImport.tsx).
//
// The server walks the list, one create after the other, and the browser only
// watches: a phone suspends a page the moment the reader leaves the app, and a
// list walked there stood still or was lost with it. Each reader has one import
// at a time. It is kept in memory: one a restart ends is not taken up again, and
// adding the file once more enters only what is missing (heldCalendarEvent).

package web

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"rolltop/backend/calendarlink"
	"rolltop/backend/store"
)

const (
	// maxCalendarImportEvents is as many as an opened file is read for
	// (icalendar.ParseOpenedFile).
	maxCalendarImportEvents = 500
	// calendarImportGiveUpAfter ends an import once this many events in a row
	// were refused: one may be at fault itself, several mean the connection or
	// the calendar is.
	calendarImportGiveUpAfter = 3
	// importMirrorAge is how old the mirror of a calendar may be when an import
	// asks it for the same event. A calendar switched off in the calendar view
	// is not polled at all, and an import may still go into it.
	importMirrorAge = time.Minute
	// calendarGoneMessage is for a calendar that was there when the page listed
	// it.
	calendarGoneMessage = "This calendar is no longer there."
)

// calendarImports holds each reader's running import, or the last one.
type calendarImports struct {
	mu     sync.Mutex
	byUser map[int64]*apiCalendarImport
}

// apiCalendarImport is an import as the browser sees it. Everything in it is
// guarded by calendarImports.mu.
type apiCalendarImport struct {
	// ID is the browser's name for the import, so that a start sent again after
	// its answer was lost finds the import instead of starting a second one.
	ID           string `json:"id"`
	CalendarID   int64  `json:"calendar_id"`
	CalendarName string `json:"calendar_name"`
	Running      bool   `json:"running"`
	Stopping     bool   `json:"stopping"`
	GaveUp       bool   `json:"gave_up"`
	// Dismissed says the reader has read how it ended. It is still answered
	// with: a second window that saw it running takes an import that is gone
	// for one a restart ended.
	Dismissed bool `json:"dismissed"`
	Total     int  `json:"total"`
	// Entered and Failures together are what was tried so far, in order.
	Entered  []apiCalendarImportEntry   `json:"entered"`
	Failures []apiCalendarImportFailure `json:"failures"`
}

type apiCalendarImportEntry struct {
	// Index is the event's place in the file, as the browser sent it.
	Index int `json:"index"`
	// Existing says the calendar held the event already.
	Existing bool `json:"existing"`
}

type apiCalendarImportFailure struct {
	Index   int    `json:"index"`
	Summary string `json:"summary"`
	StartAt string `json:"start_at"`
	EndAt   string `json:"end_at"`
	AllDay  bool   `json:"all_day"`
	Reason  string `json:"reason"`
}

// calendarImportEvent is one event to enter. Guests, copies and travel are not
// part of an import.
type calendarImportEvent struct {
	Index       int    `json:"index"`
	Summary     string `json:"summary"`
	Description string `json:"description"`
	Location    string `json:"location"`
	StartAt     string `json:"start_at"`
	EndAt       string `json:"end_at"`
	AllDay      bool   `json:"all_day"`
}

// snapshot copies an import for an answer. The lists only ever grow, so the
// copies may share their elements.
func (i *apiCalendarImport) snapshot() *apiCalendarImport {
	if i == nil {
		return nil
	}
	out := *i
	return &out
}

// current is the reader's import, or nil.
func (c *calendarImports) current(userID int64) *apiCalendarImport {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byUser[userID].snapshot()
}

// begin makes next the reader's import. A start that names the import there is
// gets that one; started is false then, and when another one is still running.
func (c *calendarImports) begin(userID int64, next *apiCalendarImport) (job *apiCalendarImport, started bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held := c.byUser[userID]; held != nil && (held.Running || held.ID == next.ID) {
		return held.snapshot(), false
	}
	if c.byUser == nil {
		c.byUser = map[int64]*apiCalendarImport{}
	}
	c.byUser[userID] = next
	return next.snapshot(), true
}

// apiCalendarImport answers under /api/calendar/import: GET reads the reader's
// import, POST starts one, POST …/stop ends it after the event it is at, and
// POST …/dismiss notes that the outcome of one that is over was read.
func (s *Server) apiCalendarImport(w http.ResponseWriter, r *http.Request, userID int64, action string) {
	if action == "" && r.Method == http.MethodGet {
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, map[string]any{"import": s.calendarImports.current(userID)})
		return
	}
	if action != "" && action != "stop" && action != "dismiss" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if action == "" {
		s.calendarImportStart(w, r, userID)
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	// Named by its id, so that a page left open does not stop or dismiss the
	// import that came after the one it shows.
	imports := &s.calendarImports
	imports.mu.Lock()
	if held := imports.byUser[userID]; held != nil && held.ID == in.ID {
		if action == "stop" {
			held.Stopping = held.Running
		} else if !held.Running {
			held.Dismissed = true
		}
	}
	imports.mu.Unlock()
	writeJSON(w, map[string]any{"import": imports.current(userID)})
}

func (s *Server) calendarImportStart(w http.ResponseWriter, r *http.Request, userID int64) {
	if !s.calendarRouter().Available() {
		writeAPIError(w, http.StatusServiceUnavailable, "Calendar sync is not available on this server.")
		return
	}
	var in struct {
		ID         string                `json:"id"`
		CalendarID int64                 `json:"calendar_id"`
		TimeZone   string                `json:"time_zone"`
		Events     []calendarImportEvent `json:"events"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.ID == "" || len(in.ID) > 64 || len(in.Events) == 0 {
		writeAPIError(w, http.StatusBadRequest, "There is nothing to add.")
		return
	}
	if len(in.Events) > maxCalendarImportEvents {
		writeAPIError(w, http.StatusBadRequest, "These are too many events to add at once.")
		return
	}
	calendar, err := s.store.Calendar(r.Context(), userID, in.CalendarID)
	if store.IsNotFound(err) {
		writeAPIError(w, http.StatusNotFound, calendarGoneMessage)
		return
	} else if err != nil {
		s.serverError(w, r, err)
		return
	}
	job, started := s.calendarImports.begin(userID, &apiCalendarImport{
		ID: in.ID, CalendarID: calendar.ID, CalendarName: calendar.Summary, Running: true, Total: len(in.Events),
		Entered: []apiCalendarImportEntry{}, Failures: []apiCalendarImportFailure{},
	})
	if started {
		go s.runCalendarImport(userID, calendar.ID, strings.TrimSpace(in.TimeZone), in.Events)
	} else if job.ID != in.ID {
		writeAPIError(w, http.StatusConflict, "Another file is still being added. Wait for it to finish, or stop it first.")
		return
	}
	writeJSON(w, map[string]any{"import": job})
}

// runCalendarImport enters the events one after the other until they are through,
// the reader stops it, too many in a row are refused, or the server ends.
func (s *Server) runCalendarImport(userID, calendarID int64, timeZone string, events []calendarImportEvent) {
	imports := &s.calendarImports
	imports.mu.Lock()
	job := imports.byUser[userID]
	imports.mu.Unlock()
	refused := 0
	for place, event := range events {
		// The first one asks for a fresh mirror whatever its age: an import that
		// a restart ended may have left an event only the provider knows.
		existing, reason := s.importCalendarEvent(userID, calendarID, timeZone, event, place == 0)
		if reason == "" && !existing {
			s.notifyCalendarChanged(userID)
		}
		imports.mu.Lock()
		if reason == "" {
			refused = 0
			job.Entered = append(job.Entered, apiCalendarImportEntry{Index: event.Index, Existing: existing})
		} else {
			refused++
			job.Failures = append(job.Failures, apiCalendarImportFailure{
				Index: event.Index, Summary: event.Summary, StartAt: event.StartAt, EndAt: event.EndAt, AllDay: event.AllDay, Reason: reason,
			})
		}
		last := place == len(events)-1
		job.GaveUp = refused >= calendarImportGiveUpAfter && !last
		over := last || job.GaveUp || job.Stopping || s.backgroundContext().Err() != nil
		job.Running = !over
		job.Stopping = job.Stopping && !over
		imports.mu.Unlock()
		if over {
			return
		}
	}
}

// importCalendarEvent enters one event, or finds that the calendar holds it.
// reason says in the reader's words why neither was possible.
func (s *Server) importCalendarEvent(userID, calendarID int64, timeZone string, in calendarImportEvent, freshMirror bool) (existing bool, reason string) {
	event, problem := calendarEventInput{
		Summary: in.Summary, Description: in.Description, Location: in.Location,
		StartAt: in.StartAt, EndAt: in.EndAt, AllDay: in.AllDay, TimeZone: timeZone,
	}.toStoreEvent()
	if problem != "" {
		return false, problem
	}
	// A shutdown lets the event at hand finish if it can, for the reason a
	// browser that leaves does not end a create.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.backgroundContext()), createTimeout)
	defer cancel()
	// Read for every event: the calendar may be hidden or gone by now, and its
	// last sync decides whether it is asked again.
	calendar, err := s.store.Calendar(ctx, userID, calendarID)
	switch {
	case store.IsNotFound(err):
		return false, calendarGoneMessage
	case err != nil:
		return false, s.calendarImportError(userID, calendarID, err)
	case !calendar.Listed:
		return false, calendarHiddenMessage
	}
	if freshMirror {
		calendar.LastSyncAt = time.Time{}
	}
	if _, err := s.heldCalendarEvent(ctx, userID, calendar, event); err == nil {
		return true, ""
	} else if !store.IsNotFound(err) {
		return false, s.calendarImportError(userID, calendarID, err)
	}
	if _, _, err := calendarlink.CreateWithTravel(ctx, s.calendarRouter(), userID, calendarID, nil, calendarlink.TravelRequest{}, event); err != nil {
		return false, s.calendarImportError(userID, calendarID, err)
	}
	return false, ""
}

// calendarImportError words a failure for the reader, and logs the one that is
// Rolltop's own.
func (s *Server) calendarImportError(userID, calendarID int64, err error) string {
	status, message := calendarErrorAnswer(err)
	if message != "" {
		return message
	}
	if status == http.StatusNotFound {
		return calendarGoneMessage
	}
	log.Printf("calendar import user_id=%d calendar_id=%d: %v", userID, calendarID, err)
	return "The event could not be saved."
}

// heldCalendarEvent finds the event of a calendar that an import would repeat.
// The mirror is brought up to date first: an old one would keep an event out
// that the reader has since deleted at the provider, or not know one that is
// there. A sync that fails is not fatal -- the create that follows meets the same
// provider and says what is wrong.
func (s *Server) heldCalendarEvent(ctx context.Context, userID int64, calendar store.Calendar, event store.CalendarEvent) (store.CalendarEvent, error) {
	if time.Since(calendar.LastSyncAt) >= importMirrorAge {
		if err := s.calendarRouter().SyncCalendar(ctx, userID, calendar.ID); err != nil {
			log.Printf("calendar sync before import user_id=%d calendar_id=%d: %v", userID, calendar.ID, err)
		}
	}
	return s.store.SameCalendarEvent(ctx, userID, calendar.ID, event)
}
