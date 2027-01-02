// File overview: Tests for entering a whole calendar file in the background.

package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

// runImport enters the events and waits for the end of it.
func (e *googleTestEnv) runImport(t *testing.T, calendarID int64, id string, events ...map[string]any) *apiCalendarImport {
	t.Helper()
	if status, _ := e.readImport(t, e.owner, http.MethodPost, "/api/calendar/import",
		map[string]any{"id": id, "calendar_id": calendarID, "events": events}); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	return e.endedImport(t, e.owner)
}

// heldByGoogle is an all-day event as Google answers with it.
func heldByGoogle(summary, location, day, next string) map[string]any {
	return map[string]any{
		"id": "held-" + day, "etag": "etag-2", "status": "confirmed", "summary": summary, "location": location,
		"start": map[string]any{"date": day}, "end": map[string]any{"date": next},
	}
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
	fake := &fakeCalendarAPI{items: []map[string]any{heldByGoogle("Bio-Tonne", "Hof", "2027-01-15", "2027-01-16")}}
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
	job := env.runImport(t, calendar.ID, "one", faulty(0), faulty(1), importEvent(2, "A", "", "2027-01-14"), faulty(3), faulty(4), faulty(5), importEvent(6, "B", "", "2027-01-14"))
	if added, _, refused := outcome(job); len(added) != 1 || len(refused) != 5 || !job.GaveUp {
		t.Fatalf("import = %+v", job)
	}
	if got := job.Failures[0]; got.Reason != "An event needs a title." || got.StartAt == "" || !got.AllDay {
		t.Fatalf("failure = %+v", got)
	}
	// With nothing left untried there is nothing to give up.
	if job := env.runImport(t, calendar.ID, "two", faulty(0), faulty(1), faulty(2)); job.GaveUp || len(job.Failures) != 3 {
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

// A calendar that cannot be read takes nothing: what the mirror does not know
// would be entered a second time.
func TestCalendarImportEntersNothingUnread(t *testing.T) {
	fake := &fakeCalendarAPI{refuseReads: http.StatusServiceUnavailable}
	env, calendar := importTestEnv(t, fake)
	events := []map[string]any{}
	for index := range 5 {
		events = append(events, importEvent(index, "Collection "+strconv.Itoa(index), "Hof", "2027-01-14"))
	}
	job := env.runImport(t, calendar.ID, "one", events...)
	if added, _, refused := outcome(job); added != nil || len(refused) != 3 || !job.GaveUp || job.Failures[2].Reason != "Google could not be reached." {
		t.Fatalf("import = %+v", job)
	}

	fake.mu.Lock()
	fake.refuseReads, fake.items = 0, []map[string]any{heldByGoogle("Collection 0", "Hof", "2027-01-14", "2027-01-15")}
	fake.mu.Unlock()
	if added, existing, refused := outcome(env.runImport(t, calendar.ID, "two", events...)); len(added) != 4 || len(existing) != 1 || refused != nil {
		t.Fatalf("added=%v existing=%v refused=%v", added, existing, refused)
	}

	if err := env.db.MarkGoogleConnectionReauthRequired(context.Background(), env.owner.ID, calendar.GoogleConnectionID, "revoked"); err != nil {
		t.Fatal(err)
	}
	if job := env.runImport(t, calendar.ID, "three", events[0]); len(job.Failures) != 1 || job.Failures[0].Reason != "This Google account needs to be authorized again." {
		t.Fatalf("import = %+v", job)
	}
}

// Every import asks the provider for itself, however recent the last sync is and
// whatever becomes of its first event.
func TestCalendarImportReadsTheCalendarItself(t *testing.T) {
	fake := &fakeCalendarAPI{}
	env, calendar := importTestEnv(t, fake)
	env.runImport(t, calendar.ID, "one", importEvent(0, "A", "", "2027-01-14"))
	fake.mu.Lock()
	fake.items = []map[string]any{heldByGoogle("Bio-Tonne", "Hof", "2027-01-15", "2027-01-16")}
	fake.mu.Unlock()
	job := env.runImport(t, calendar.ID, "two", importEvent(0, "", "", "2027-01-14"), importEvent(1, "Bio-Tonne", "Hof", "2027-01-15"))
	if added, existing, refused := outcome(job); added != nil || len(existing) != 1 || len(refused) != 1 {
		t.Fatalf("added=%v existing=%v refused=%v", added, existing, refused)
	}
}

// The ordinary sync of a Microsoft calendar ends four months ahead.
func TestCalendarImportReadsAllOfAMicrosoftCalendar(t *testing.T) {
	env := newGoogleTestEnv(t)
	fake := &fakeGraphAPI{serveView: true}
	withMicrosoft(t, env, fake)
	connection := storedMicrosoftConnection(t, env, env.owner, "reader@contoso.example")
	calendar := storedMicrosoftCalendar(t, env, env.owner, connection.ID)
	day := time.Now().UTC().AddDate(0, 8, 0).Truncate(24 * time.Hour)
	env.runImport(t, calendar.ID, "one", importEvent(0, "A", "", day.Format(time.DateOnly)))
	fake.mu.Lock()
	fake.events["held"] = map[string]any{
		"id": "held", "@odata.etag": `W/"1"`, "subject": "Bio-Tonne", "isAllDay": true, "isOrganizer": true,
		"start": map[string]any{"dateTime": day.Format("2006-01-02T15:04:05.0000000"), "timeZone": "UTC"},
		"end":   map[string]any{"dateTime": day.AddDate(0, 0, 1).Format("2006-01-02T15:04:05.0000000"), "timeZone": "UTC"},
	}
	fake.mu.Unlock()
	job := env.runImport(t, calendar.ID, "two", importEvent(0, "Bio-Tonne", "", day.Format(time.DateOnly)))
	if _, existing, _ := outcome(job); len(existing) != 1 {
		t.Fatalf("import = %+v", job)
	}
}

// Whoever picked the wrong calendar stops it while it is still being read.
func TestCalendarImportStoppedWhileReadingEntersNothing(t *testing.T) {
	asked, answer := make(chan struct{}, 1), make(chan struct{})
	fake := &fakeCalendarAPI{onRead: func() {
		asked <- struct{}{}
		<-answer
	}}
	env, calendar := importTestEnv(t, fake)
	if status, _ := env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import", map[string]any{
		"id": "one", "calendar_id": calendar.ID, "events": []map[string]any{importEvent(0, "A", "", "2027-01-14")},
	}); status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	<-asked
	env.readImport(t, env.owner, http.MethodPost, "/api/calendar/import/stop", map[string]any{"id": "one"})
	close(answer)
	if job := env.endedImport(t, env.owner); len(job.Entered) != 0 || len(job.Failures) != 0 || job.Stopping {
		t.Fatalf("import = %+v", job)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.created != 0 {
		t.Fatalf("Google was asked to create %d events", fake.created)
	}
}

// An event Google answers with 400 stays refused however often it is sent.
func TestCalendarImportSaysWhatTheProviderDoesNotAccept(t *testing.T) {
	env, calendar := importTestEnv(t, &fakeCalendarAPI{refuseCreates: http.StatusBadRequest})
	job := env.runImport(t, calendar.ID, "one", importEvent(0, "A", "", "2027-01-14"))
	if len(job.Failures) != 1 || !strings.HasPrefix(job.Failures[0].Reason, "Google did not accept this.") {
		t.Fatalf("import = %+v", job)
	}
}

type panickingConnections struct{ calendarConnections }

func (panickingConnections) Get(context.Context, int64, int64) (store.GoogleConnection, error) {
	panic("unexpected answer")
}

func TestCalendarImportSurvivesAPanic(t *testing.T) {
	env, calendar := importTestEnv(t, &fakeCalendarAPI{})
	env.server.googleCalendar.Connections = panickingConnections{}
	job := env.runImport(t, calendar.ID, "one", importEvent(0, "A", "", "2027-01-14"))
	if len(job.Failures) != 1 || job.Failures[0].Reason != calendarImportFailedMessage {
		t.Fatalf("import = %+v", job)
	}
}

// A file page from before the server walked the list goes on with a file it
// entered part of. A plain create is not asked what the calendar holds.
func TestCalendarEventCreateRefusesAnOutdatedFilePage(t *testing.T) {
	fake := &fakeCalendarAPI{}
	env, calendar := importTestEnv(t, fake)
	input := importEvent(0, "A", "", "2027-01-14")
	input["calendar_id"] = calendar.ID
	create := func() int {
		t.Helper()
		body, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		return env.send(t, env.owner, http.MethodPost, "/api/calendar/events", body).Code
	}
	for range 2 {
		if status := create(); status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
	}
	input["skip_existing"] = true
	if status := create(); status != http.StatusConflict {
		t.Fatalf("status = %d, want 409", status)
	}
	if fake.created != 2 {
		t.Fatalf("Google was asked to create %d events, want 2", fake.created)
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
