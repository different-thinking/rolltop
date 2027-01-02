// File overview: Entering every event of an opened calendar file into one
// calendar (CalendarImport.tsx).
//
// The server walks the list, one create after the other, and the browser only
// watches: a phone suspends a page the moment the reader leaves the app, and a
// list walked there stood still or was lost with it. Each reader has one import
// at a time. It is kept in memory: one a restart ends is not taken up again, and
// adding the file once more enters only what is missing (readImportMirror).

package web

import (
	"context"
	"log"
	"net/http"
	"runtime/debug"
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
	// importMirrorAge is how long an import goes by what it last read of the
	// calendar. One switched off in the calendar view is not polled at all, and
	// an import may still go into it.
	importMirrorAge = time.Minute
	// calendarGoneMessage is for a calendar that was there when the page listed
	// it.
	calendarGoneMessage = "This calendar is no longer there."
	// calendarImportFailedMessage is for a failure of Rolltop's own, which the
	// log explains.
	calendarImportFailedMessage = "The event could not be saved."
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

// calendarImportRun is an import at work.
type calendarImportRun struct {
	userID, calendarID int64
	timeZone           string
	job                *apiCalendarImport
	// mirrorReadAt is when this import last read the calendar at its provider.
	mirrorReadAt time.Time
}

// runCalendarImport enters the events one after the other until they are through,
// the reader stops it, too many in a row are refused, or the server ends.
func (s *Server) runCalendarImport(userID, calendarID int64, timeZone string, events []calendarImportEvent) {
	imports := &s.calendarImports
	imports.mu.Lock()
	job := imports.byUser[userID]
	imports.mu.Unlock()
	run := &calendarImportRun{userID: userID, calendarID: calendarID, timeZone: timeZone, job: job}
	refused := 0
	for place, event := range events {
		entry, reason := s.importCalendarEvent(run, event)
		if entry != nil && !entry.Existing {
			s.notifyCalendarChanged(userID)
		}
		imports.mu.Lock()
		switch {
		case reason != "":
			refused++
			job.Failures = append(job.Failures, apiCalendarImportFailure{
				Index: event.Index, Summary: event.Summary, StartAt: event.StartAt, EndAt: event.EndAt, AllDay: event.AllDay, Reason: reason,
			})
		case entry != nil:
			refused = 0
			job.Entered = append(job.Entered, *entry)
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

// calendarImportEnds says whether the import is to enter nothing more, because
// the reader stopped it or the server ends.
func (s *Server) calendarImportEnds(job *apiCalendarImport) bool {
	s.calendarImports.mu.Lock()
	defer s.calendarImports.mu.Unlock()
	return job.Stopping || s.backgroundContext().Err() != nil
}

// importCalendarEvent enters one event, or finds that the calendar holds it.
// reason says in the reader's words why neither was possible. Without an entry
// and a reason the event was not tried: the import was ended before it.
func (s *Server) importCalendarEvent(run *calendarImportRun, in calendarImportEvent) (entry *apiCalendarImportEntry, reason string) {
	// net/http catches a panic in a request. Nothing does in this goroutine, and
	// one event would end the server for everybody.
	defer func() {
		if recovered := recover(); recovered != nil {
			// Its type only: the value may quote the event.
			log.Printf("calendar import panicked user_id=%d calendar_id=%d panic_type=%T\n%s", run.userID, run.calendarID, recovered, debug.Stack())
			entry, reason = nil, calendarImportFailedMessage
		}
	}()
	event, problem := calendarEventInput{
		Summary: in.Summary, Description: in.Description, Location: in.Location,
		StartAt: in.StartAt, EndAt: in.EndAt, AllDay: in.AllDay, TimeZone: run.timeZone,
	}.toStoreEvent()
	if problem != "" {
		return nil, problem
	}
	// A shutdown lets the event at hand finish if it can, for the reason a
	// browser that leaves does not end a create.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.backgroundContext()), createTimeout)
	defer cancel()
	// Read for every event: the calendar may be hidden or gone by now.
	calendar, err := s.store.Calendar(ctx, run.userID, run.calendarID)
	switch {
	case store.IsNotFound(err):
		return nil, calendarGoneMessage
	case err != nil:
		return nil, s.calendarImportError(run, err)
	case !calendar.Listed:
		return nil, calendarHiddenMessage
	}
	if err := s.readImportMirror(ctx, run, calendar); err != nil {
		return nil, s.calendarImportError(run, err)
	}
	// That may have taken minutes, and whoever noticed the wrong calendar
	// meanwhile wants nothing entered there.
	if s.calendarImportEnds(run.job) {
		return nil, ""
	}
	if _, err := s.store.SameCalendarEvent(ctx, run.userID, run.calendarID, event); err == nil {
		return &apiCalendarImportEntry{Index: in.Index, Existing: true}, ""
	} else if !store.IsNotFound(err) {
		return nil, s.calendarImportError(run, err)
	}
	if _, _, err := calendarlink.CreateWithTravel(ctx, s.calendarRouter(), run.userID, run.calendarID, nil, calendarlink.TravelRequest{}, event); err != nil {
		return nil, s.calendarImportError(run, err)
	}
	return &apiCalendarImportEntry{Index: in.Index}, ""
}

// calendarImportError words a failure for the reader, and logs the one that is
// Rolltop's own.
func (s *Server) calendarImportError(run *calendarImportRun, err error) string {
	status, message := calendarErrorAnswer(err)
	if message != "" {
		return message
	}
	if status == http.StatusNotFound {
		return calendarGoneMessage
	}
	log.Printf("calendar import user_id=%d calendar_id=%d: %v", run.userID, run.calendarID, err)
	return calendarImportFailedMessage
}

// readImportMirror brings the mirror up to date that an import compares its
// events with: an old one would keep an event out that the reader has since
// deleted at the provider, or not know one that is there. An import reads it
// itself before its first event, whatever the last poll did: one that a restart
// ended may have left an event only the provider knows. A calendar that cannot be
// read takes no event, or everything in it would be entered once more.
func (s *Server) readImportMirror(ctx context.Context, run *calendarImportRun, calendar store.Calendar) error {
	if time.Since(run.mirrorReadAt) < importMirrorAge {
		return nil
	}
	if run.mirrorReadAt.IsZero() && calendar.IsMicrosoft() {
		// Its ordinary sync reads the next four months, and a file may hold a
		// whole year.
		if err := s.store.MarkCalendarFullRead(ctx, run.userID, calendar.ID, time.Time{}); err != nil {
			return err
		}
	}
	if err := s.calendarRouter().SyncCalendar(ctx, run.userID, calendar.ID); err != nil {
		return err
	}
	run.mirrorReadAt = time.Now()
	return nil
}
