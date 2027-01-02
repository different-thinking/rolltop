// File overview: A calendar file the reader opened themselves -- an .ics on
// their phone, handed over by the Android app -- read for the same card a
// mailed invitation gets.
//
// The file is read and forgotten: nothing of it is stored, and nothing is
// written to a calendar. Adding goes through the ordinary create route, from the
// event dialog exactly as for a message's calendar (message_calendar.go), or
// one event after the other when the reader adds all of them (CalendarImport).

package web

import (
	"errors"
	"io"
	"net/http"

	"rolltop/backend/icalendar"
	"rolltop/backend/mailparse"
	"rolltop/backend/store"
)

// maxCalendarFileBytes bounds an opened file, as a message's part is bounded.
const maxCalendarFileBytes = 1 << 20

// apiCalendarFile answers POST /api/calendar/file, whose body is the file. No
// answer by mail is offered: without the message the invitation came in, there
// is no telling which account received it.
func (s *Server) apiCalendarFile(w http.ResponseWriter, r *http.Request, user store.User) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCalendarFileBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "This calendar file is too large to open.")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "The calendar file could not be read.")
		return
	}
	calendar, err := icalendar.ParseOpenedFile(mailparse.DecodeCalendar(data, ""))
	if err != nil {
		writeAPIError(w, http.StatusUnprocessableEntity, "This is not a calendar file.")
		return
	}
	s.writeCalendarCard(w, r, user, calendar, false)
}
