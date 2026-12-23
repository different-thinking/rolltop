// File overview: Tests for the links a calendar event hands to the browser.

package web

import (
	"testing"

	"rolltop/backend/store"
)

func TestCalendarEventLinksOpenOnlyWebPages(t *testing.T) {
	for raw, want := range map[string]string{
		"https://teams.example.test/join?a=1&b=%20c": "https://teams.example.test/join?a=1&b=%20c",
		"http://meet.example.test/x":                 "http://meet.example.test/x",
		"HTTPS://meet.example.test/x":                "https://meet.example.test/x",
		"javascript:void(0)":                         "",
		"data:text/html,x":                           "",
		"/logout":                                    "",
		"//meet.example.test/x":                      "",
		"":                                           "",
	} {
		event := apiCalendarEventFromStore(store.CalendarEvent{HTMLLink: raw, OnlineMeetingURL: raw})
		if event.HTMLLink != want || event.OnlineMeetingURL != want {
			t.Errorf("%q = %q, %q, want %q", raw, event.HTMLLink, event.OnlineMeetingURL, want)
		}
	}
}
