// File overview: Tests for entering a whole calendar file in the background.

package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"rolltop/backend/store"
)

type importPayload struct {
	Import *apiCalendarImport `json:"import"`
}

func (e *googleTestEnv) readImport(t *testing.T, user store.User, method, target string, body map[string]any) (int, *apiCalendarImport) {
	t.Helper()
	var encoded []byte
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	response := e.send(t, user, method, target, encoded)
	var payload importPayload
	if response.Code == http.StatusOK {
		if err := json.NewDecoder(response.Body).Decode(&payload); err != nil {
			t.Fatal(err)
		}
	}
	return response.Code, payload.Import
}

// endedImport waits for the reader's import to be over.
func (e *googleTestEnv) endedImport(t *testing.T, user store.User) *apiCalendarImport {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		if _, job := e.readImport(t, user, http.MethodGet, "/api/calendar/import", nil); job == nil || !job.Running {
			return job
		}
	}
	t.Fatal("the import did not end")
	return nil
}

func importEvent(index int, summary, location, day string) map[string]any {
	start, err := time.Parse(time.DateOnly, day)
	if err != nil {
		panic(err)
	}
	return map[string]any{
		"index": index, "summary": summary, "location": location, "all_day": true,
		"start_at": start.Format(time.RFC3339), "end_at": start.AddDate(0, 0, 1).Format(time.RFC3339),
	}
}

func importTestEnv(t *testing.T, fake *fakeCalendarAPI) (*googleTestEnv, store.Calendar) {
	t.Helper()
	env := newGoogleTestEnv(t)
	connection := env.connect(t, env.owner)
	calendar := storedCalendar(t, env, env.owner, connection.ID, store.CalendarAccessRoleOwner)
	withCalendarSync(t, env, fake, true)
	return env, calendar
}

// outcome is what became of each event, in the order they were tried.
func outcome(job *apiCalendarImport) (added, existing, refused []int) {
	for _, entry := range job.Entered {
		if entry.Existing {
			existing = append(existing, entry.Index)
		} else {
			added = append(added, entry.Index)
		}
	}
	for _, failure := range job.Failures {
		refused = append(refused, failure.Index)
	}
	return added, existing, refused
}

// The list is walked without the browser: a phone that suspends the page after
// the start, or loses the answer to it, changes nothing.
func TestCalendarImportRunsWithoutTheBrowser(t *testing.T) {
	fake := &fakeCalendarAPI{}
	env, calendar := importTestEnv(t, fake)
	events := []map[string]any{}
	for index := range 30 {
		events = append(events, importEvent(index, "Collection "+strconv.Itoa(index), "Hof", "2027-01-14"))
	}
	body, err := json.Marshal(map[string]any{"id": "one", "calendar_id": calendar.ID, "events": events})
	if err != nil {
		t.Fatal(err)
	}
	request := env.request(t, env.owner, http.MethodPost, "/api/calendar/import", body)
	ctx, leave := context.WithCancel(request.Context())
	env.server.handleAPI(httptest.NewRecorder(), request.WithContext(ctx))
	leave()

	// Sent again, the start finds the import it began.
	status, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import",
		map[string]any{"id": "one", "calendar_id": calendar.ID, "events": events})
	if status != http.StatusOK || job == nil || job.ID != "one" || job.Total != 30 {
		t.Fatalf("repeated start: status=%d import=%+v", status, job)
	}
	job = env.endedImport(t, env.owner)
	if added, existing, refused := outcome(job); len(added) != 30 || existing != nil || refused != nil || job.GaveUp {
		t.Fatalf("import = %+v", job)
	}
	if job.CalendarName != "Work" {
		t.Fatalf("calendar name = %q", job.CalendarName)
	}
	fake.mu.Lock()
	created := fake.created
	fake.mu.Unlock()
	if created != 30 {
		t.Fatalf("Google was asked to create %d events, want 30", created)
	}

	// The outcome waits for its reader and nobody else, until it is dismissed.
	if _, job := env.readImport(t, env.other, http.MethodGet, "/api/calendar/import", nil); job != nil {
		t.Fatalf("another reader was shown %+v", job)
	}
	if _, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/dismiss", map[string]any{"id": "another"}); job == nil || job.Dismissed {
		t.Fatal("dismissing another import dismissed this one")
	}
	if _, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/dismiss", map[string]any{"id": "one"}); job == nil || !job.Dismissed {
		t.Fatalf("after dismissing = %+v", job)
	}
}

// Adding a calendar file again enters only what the calendar does not hold yet.
// Google is asked first: what the mirror holds may be long gone there, and what
// is there may be missing here. It is not asked again for every event.
func TestCalendarImportSkipsWhatTheCalendarHolds(t *testing.T) {
	fake := &fakeCalendarAPI{items: []map[string]any{{
		"id": "elsewhere", "etag": "etag-2", "status": "confirmed", "summary": "Bio-Tonne", "location": "Hof",
		"start": map[string]any{"date": "2027-01-15"}, "end": map[string]any{"date": "2027-01-16"},
	}}}
	env, calendar := importTestEnv(t, fake)
	gone := storedEvent(t, env, env.owner, calendar.ID, time.Date(2027, 1, 14, 9, 0, 0, 0, time.UTC))

	status, _ := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import", map[string]any{
		"id": "one", "calendar_id": calendar.ID, "events": []map[string]any{
			{"index": 0, "summary": gone.Summary, "start_at": gone.StartAt.Format(time.RFC3339), "end_at": gone.EndAt.Format(time.RFC3339)},
			importEvent(1, "Bio-Tonne", "Hof", "2027-01-15"),
			importEvent(2, "Restabfall", "Hof", "2027-01-14"),
			importEvent(3, "Restabfall", "Hof", "2027-01-14"),
			importEvent(4, "Restabfall", "Hof", "2027-01-28"),
			importEvent(5, "Restabfall", "Garten", "2027-01-14"),
			importEvent(6, "Bio-Tonne", "Hof", "2027-01-14"),
		},
	})
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	job := env.endedImport(t, env.owner)
	added, existing, refused := outcome(job)
	if len(added) != 5 || len(existing) != 2 || existing[0] != 1 || existing[1] != 3 || refused != nil {
		t.Fatalf("added=%v existing=%v refused=%v", added, existing, refused)
	}
	if _, err := env.db.SameCalendarEvent(context.Background(), env.owner.ID, calendar.ID, store.CalendarEvent{
		Summary: "Restabfall", Location: "Garten", AllDay: true,
		StartAt: time.Date(2027, 1, 14, 0, 0, 0, 0, time.UTC), EndAt: time.Date(2027, 1, 15, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("an added event is not in the mirror: %v", err)
	}
}

// One event may be at fault itself and is gone past; three in a row end it.
func TestCalendarImportGoesPastARefusalAndGivesUpAfterThree(t *testing.T) {
	env, calendar := importTestEnv(t, &fakeCalendarAPI{})
	faulty := func(index int) map[string]any { return importEvent(index, "", "Hof", "2027-01-14") }
	start := func(id string, events ...map[string]any) *apiCalendarImport {
		t.Helper()
		if status, _ := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import",
			map[string]any{"id": id, "calendar_id": calendar.ID, "events": events}); status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
		return env.endedImport(t, env.owner)
	}
	job := start("one", faulty(0), faulty(1), importEvent(2, "A", "", "2027-01-14"), faulty(3), faulty(4), faulty(5), importEvent(6, "B", "", "2027-01-14"))
	if added, _, refused := outcome(job); len(added) != 1 || len(refused) != 5 || !job.GaveUp {
		t.Fatalf("import = %+v", job)
	}
	if got := job.Failures[0]; got.Reason != "An event needs a title." || got.StartAt == "" || !got.AllDay {
		t.Fatalf("failure = %+v", got)
	}
	// With nothing left untried there is nothing to give up.
	if job := start("two", faulty(0), faulty(1), faulty(2)); job.GaveUp || len(job.Failures) != 3 {
		t.Fatalf("import = %+v", job)
	}
}

// The reader stops it after the event it is at, and starts no second one beside
// it.
func TestCalendarImportStops(t *testing.T) {
	asked, answer := make(chan struct{}, 1), make(chan struct{})
	fake := &fakeCalendarAPI{onCreate: func() {
		asked <- struct{}{}
		<-answer
	}}
	env, calendar := importTestEnv(t, fake)
	input := map[string]any{"id": "one", "calendar_id": calendar.ID, "events": []map[string]any{
		importEvent(0, "A", "", "2027-01-14"), importEvent(1, "B", "", "2027-01-14"),
	}}
	if status, _ := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import", input); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	<-asked
	input["id"] = "two"
	if status, _ := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import", input); status != http.StatusConflict {
		t.Fatalf("a second import: status = %d, want 409", status)
	}
	if _, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/dismiss", map[string]any{"id": "one"}); job == nil || job.Dismissed {
		t.Fatalf("a running import was dismissed: %+v", job)
	}
	if _, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/stop", map[string]any{"id": "two"}); job == nil || job.Stopping {
		t.Fatalf("another import's stop reached this one: %+v", job)
	}
	if _, job := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/stop", map[string]any{"id": "one"}); job == nil || !job.Stopping {
		t.Fatalf("stopped = %+v", job)
	}
	close(answer)
	job := env.endedImport(t, env.owner)
	if added, _, _ := outcome(job); len(added) != 1 || job.Stopping || job.GaveUp {
		t.Fatalf("import = %+v", job)
	}
}

func TestCalendarImportRefusesWhatItCannotStart(t *testing.T) {
	env, calendar := importTestEnv(t, &fakeCalendarAPI{})
	event := importEvent(0, "A", "", "2027-01-14")
	tooMany := make([]map[string]any, maxCalendarImportEvents+1)
	for index := range tooMany {
		tooMany[index] = event
	}
	for name, test := range map[string]struct {
		user   store.User
		body   map[string]any
		status int
	}{
		"no events":                 {env.owner, map[string]any{"id": "x", "calendar_id": calendar.ID}, http.StatusBadRequest},
		"no name":                   {env.owner, map[string]any{"calendar_id": calendar.ID, "events": []any{event}}, http.StatusBadRequest},
		"too many events":           {env.owner, map[string]any{"id": "x", "calendar_id": calendar.ID, "events": tooMany}, http.StatusBadRequest},
		"another reader's calendar": {env.other, map[string]any{"id": "x", "calendar_id": calendar.ID, "events": []any{event}}, http.StatusNotFound},
	} {
		if status, _ := env.readImport(t, test.user, http.MethodPost, "/api/calendar/import", test.body); status != test.status {
			t.Errorf("%s: status = %d, want %d", name, status, test.status)
		}
		if job := env.server.calendarImports.current(test.user.ID); job != nil {
			t.Errorf("%s: started %+v", name, job)
		}
	}

	// Hidden since the page listed it: no event goes where the week never
	// shows it.
	if err := env.db.SetCalendarListed(context.Background(), env.owner.ID, calendar.ID, false); err != nil {
		t.Fatal(err)
	}
	env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import", map[string]any{"id": "x", "calendar_id": calendar.ID, "events": []any{event}})
	if job := env.endedImport(t, env.owner); len(job.Failures) != 1 || job.Failures[0].Reason != calendarHiddenMessage {
		t.Fatalf("import = %+v", job)
	}
}
