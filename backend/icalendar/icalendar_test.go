package icalendar

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func crlf(s string) []byte {
	return []byte(strings.ReplaceAll(strings.TrimPrefix(s, "\n"), "\n", "\r\n"))
}

func TestParseGoogleInvitation(t *testing.T) {
	cal, err := Parse(crlf(`
BEGIN:VCALENDAR
PRODID:-//Google Inc//Google Calendar 70.9054//EN
VERSION:2.0
METHOD:REQUEST
BEGIN:VTIMEZONE
TZID:Europe/Berlin
END:VTIMEZONE
BEGIN:VEVENT
DTSTART;TZID=Europe/Berlin:20261012T100000
DTEND;TZID=Europe/Berlin:20261012T113000
UID:abc123@google.com
ORGANIZER;CN=Anna Example:mailto:anna@example.com
ATTENDEE;CUTYPE=INDIVIDUAL;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION;CN="Bob, the Builder";X-NUM-GUESTS=0:mailto:bob@example.com
ATTENDEE;CN=carol@example.com:mailto:carol@example.com
DESCRIPTION:Agenda:\n1. Budget\, plans\n2. Questions; answers
LOCATION:Room 4\, second floor
SUMMARY:Quarterly review
STATUS:CONFIRMED
SEQUENCE:2
BEGIN:VALARM
ACTION:DISPLAY
DESCRIPTION:This is an event reminder
TRIGGER:-P0DT0H10M0S
END:VALARM
END:VEVENT
END:VCALENDAR
`))
	if err != nil {
		t.Fatal(err)
	}
	if cal.Method != "REQUEST" || len(cal.Events) != 1 {
		t.Fatalf("calendar = %+v", cal)
	}
	event := cal.Events[0]
	if event.Summary != "Quarterly review" || event.Location != "Room 4, second floor" {
		t.Fatalf("text = %q / %q", event.Summary, event.Location)
	}
	if event.Description != "Agenda:\n1. Budget, plans\n2. Questions; answers" {
		t.Fatalf("description = %q", event.Description)
	}
	wantStart := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	if !event.Start.Equal(wantStart) || !event.End.Equal(wantStart.Add(90*time.Minute)) {
		t.Fatalf("bounds = %v - %v", event.Start, event.End)
	}
	if event.AllDay || event.Floating || event.TimeZone != "Europe/Berlin" {
		t.Fatalf("flags = %+v", event)
	}
	if event.Organizer != (Person{Name: "Anna Example", Email: "anna@example.com"}) {
		t.Fatalf("organizer = %+v", event.Organizer)
	}
	if len(event.Attendees) != 2 || event.Attendees[0].Name != "Bob, the Builder" || event.Attendees[1] != (Person{Email: "carol@example.com"}) {
		t.Fatalf("attendees = %+v", event.Attendees)
	}
	if event.UID != "abc123@google.com" || event.Sequence != 2 || event.Status != "CONFIRMED" {
		t.Fatalf("ids = %+v", event)
	}
}

// Outlook writes a Windows zone name and its own definition of it; a name the
// table does not know is read from that definition.
func TestParseOutlookZoneDefinition(t *testing.T) {
	data := crlf(`
BEGIN:VCALENDAR
METHOD:REQUEST
PRODID:Microsoft Exchange Server 2010
VERSION:2.0
BEGIN:VTIMEZONE
TZID:Customized Time Zone
BEGIN:STANDARD
DTSTART:16010101T030000
TZOFFSETFROM:+0200
TZOFFSETTO:+0100
RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=10
END:STANDARD
BEGIN:DAYLIGHT
DTSTART:16010101T020000
TZOFFSETFROM:+0100
TZOFFSETTO:+0200
RRULE:FREQ=YEARLY;INTERVAL=1;BYDAY=-1SU;BYMONTH=3
END:DAYLIGHT
END:VTIMEZONE
BEGIN:VEVENT
ORGANIZER;CN=Max Muster:mailto:max@example.de
SUMMARY;LANGUAGE=de-DE:Abstimmung
DTSTART;TZID=Customized Time Zone:20261124T140000
DTEND;TZID=Customized Time Zone:20261124T150000
UID:040000008200E00074C5B7101A82E00800000000
RRULE:FREQ=WEEKLY;BYDAY=TU
LOCATION;LANGUAGE=de-DE:Microsoft Teams-Besprechung
END:VEVENT
BEGIN:VEVENT
SUMMARY:Sommer
DTSTART;TZID=Customized Time Zone:20260715T090000
DURATION:PT45M
UID:second
END:VEVENT
END:VCALENDAR
`)
	cal, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(cal.Events) != 2 {
		t.Fatalf("events = %+v", cal.Events)
	}
	winter := cal.Events[0]
	if want := time.Date(2026, 11, 24, 13, 0, 0, 0, time.UTC); !winter.Start.Equal(want) || !winter.End.Equal(want.Add(time.Hour)) {
		t.Fatalf("winter = %v - %v", winter.Start, winter.End)
	}
	if !winter.Recurring || winter.Floating || winter.TimeZone != "" {
		t.Fatalf("winter flags = %+v", winter)
	}
	summer := cal.Events[1]
	if want := time.Date(2026, 7, 15, 7, 0, 0, 0, time.UTC); !summer.Start.Equal(want) || !summer.End.Equal(want.Add(45*time.Minute)) {
		t.Fatalf("summer = %v - %v", summer.Start, summer.End)
	}
}

func TestParseWindowsZoneName(t *testing.T) {
	cal, err := Parse(crlf(`
BEGIN:VCALENDAR
BEGIN:VEVENT
DTSTART;TZID="W. Europe Standard Time":20260301T090000
DTEND;TZID="W. Europe Standard Time":20260301T100000
SUMMARY:Call
END:VEVENT
END:VCALENDAR
`))
	if err != nil {
		t.Fatal(err)
	}
	event := cal.Events[0]
	if want := time.Date(2026, 3, 1, 8, 0, 0, 0, time.UTC); !event.Start.Equal(want) {
		t.Fatalf("start = %v", event.Start)
	}
	if event.TimeZone != "Europe/Berlin" {
		t.Fatalf("zone = %q", event.TimeZone)
	}
}

func TestParseAllDayAndFloating(t *testing.T) {
	cal, err := Parse([]byte("BEGIN:VCALENDAR\nMETHOD:PUBLISH\nBEGIN:VEVENT\nDTSTART;VALUE=DATE:20261224\nDTEND;VALUE=DATE:20261227\nSUMMARY:Feiertage\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nDTSTART;VALUE=DATE:20261231\nSUMMARY:Silvester\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nDTSTART:20261101T083000\nDURATION:PT1H\nSUMMARY:Floating\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nSUMMARY:No start\nEND:VEVENT\nEND:VCALENDAR\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cal.Events) != 3 {
		t.Fatalf("events = %+v", cal.Events)
	}
	holidays := cal.Events[0]
	if !holidays.AllDay || !holidays.Start.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) || !holidays.End.Equal(time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("holidays = %+v", holidays)
	}
	eve := cal.Events[1]
	if !eve.AllDay || !eve.End.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("one day = %+v", eve)
	}
	floating := cal.Events[2]
	if !floating.Floating || floating.Start != time.Date(2026, 11, 1, 8, 30, 0, 0, time.UTC) || floating.End.Sub(floating.Start) != time.Hour {
		t.Fatalf("floating = %+v", floating)
	}
}

func TestParseFoldedLinesAndCancel(t *testing.T) {
	cal, err := Parse(crlf(`
BEGIN:VCALENDAR
METHOD:CANCEL
BEGIN:VEVENT
UID:x
DTSTART:20261012T100000Z
DTEND:20261012T110000Z
SUMMARY:A very long title that a producer
 folded over two lines
DESCRIPTION:Line one\nLine
	two
STATUS:CANCELLED
END:VEVENT
END:VCALENDAR
`))
	if err != nil {
		t.Fatal(err)
	}
	event := cal.Events[0]
	if cal.Method != "CANCEL" || event.Status != "CANCELLED" {
		t.Fatalf("method = %q status = %q", cal.Method, event.Status)
	}
	if event.Summary != "A very long title that a producerfolded over two lines" {
		t.Fatalf("summary = %q", event.Summary)
	}
	if event.Description != "Line one\nLinetwo" {
		t.Fatalf("description = %q", event.Description)
	}
	if !event.Start.Equal(time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("start = %v", event.Start)
	}
}

func TestParseRejectsNonCalendar(t *testing.T) {
	if _, err := Parse([]byte("hello world")); err != ErrNoCalendar {
		t.Fatalf("err = %v", err)
	}
}

func TestParseDuration(t *testing.T) {
	for value, want := range map[string]duration{
		"P1D":        {days: 1},
		"PT1H30M":    {seconds: 5400},
		"P2W":        {days: 14},
		"P1DT2H":     {days: 1, seconds: 7200},
		"-PT15M":     {negative: true, seconds: 900},
		"P0DT0H0M0S": {},
	} {
		got, ok := parseDuration(value)
		if !ok || got != want {
			t.Errorf("parseDuration(%q) = %+v, %v; want %+v", value, got, ok, want)
		}
	}
	for _, bad := range []string{"", "1H", "PT", "P1H", "PT1D", "P1"} {
		if _, ok := parseDuration(bad); ok && bad != "PT" {
			t.Errorf("parseDuration(%q) accepted", bad)
		}
	}
}

func TestNthWeekday(t *testing.T) {
	// The last Sunday of March 2026 is the 29th, of October the 25th; the
	// second Sunday of March 2026 is the 8th.
	if got := nthWeekday(2026, 3, time.Sunday, -1); got != 29 {
		t.Fatalf("last Sunday of March = %d", got)
	}
	if got := nthWeekday(2026, 10, time.Sunday, -1); got != 25 {
		t.Fatalf("last Sunday of October = %d", got)
	}
	if got := nthWeekday(2026, 3, time.Sunday, 2); got != 8 {
		t.Fatalf("second Sunday of March = %d", got)
	}
}

func TestParseRejoinsCharacterSplitAcrossFold(t *testing.T) {
	// "Café" with the two octets of é folded onto two lines.
	data := []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\\,b\r\nDTSTART:20261124T130000Z\r\nSUMMARY:Caf\xc3\r\n \xa9\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	cal, err := Parse(data)
	if err != nil || len(cal.Events) != 1 {
		t.Fatalf("events = %d (%v)", len(cal.Events), err)
	}
	if got := cal.Events[0].Summary; got != "Café" {
		t.Fatalf("summary = %q, want Café", got)
	}
	if got := cal.Events[0].UID; got != "a,b" {
		t.Fatalf("uid = %q, want a,b", got)
	}
}

func TestParseOffsetRejectsOutOfRangeParts(t *testing.T) {
	if got, ok := parseOffset("+0130"); !ok || got != 90*time.Minute {
		t.Fatalf("+0130 = %v, %v", got, ok)
	}
	if got, ok := parseOffset("-043000"); !ok || got != -(4*time.Hour+30*time.Minute) {
		t.Fatalf("-043000 = %v, %v", got, ok)
	}
	for _, bad := range []string{"+9999", "+2400", "+0160", "+010060", "0100", "+1"} {
		if _, ok := parseOffset(bad); ok {
			t.Errorf("parseOffset(%q) accepted", bad)
		}
	}
}

// The size of a mailed object is the sender's to choose, so reading one must
// not cost more than its size: a zone name tried part by part and an END
// searched for in everything still open both grew with its square.
func TestParseCostStaysWithTheSizeOfTheObject(t *testing.T) {
	cases := map[string]string{
		"zone name with many parts": "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:1\nDTSTART;TZID=" + strings.Repeat("a/", 400_000) + ":20260101T100000\nEND:VEVENT\nEND:VCALENDAR\n",
		"END that closes nothing":   "BEGIN:VCALENDAR\n" + strings.Repeat("BEGIN:A\n", 60_000) + strings.Repeat("END:B\n", 60_000) + "END:VCALENDAR\n",
	}
	for name, data := range cases {
		started := time.Now()
		if _, err := Parse([]byte(data)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if took := time.Since(started); took > 5*time.Second {
			t.Errorf("%s: %d bytes took %v", name, len(data), took)
		}
	}
}

func TestParseReadsPrefixedZonesAndSkipsUnclosedComponents(t *testing.T) {
	data := "BEGIN:VCALENDAR\nBEGIN:VEVENT\nUID:1\n" +
		"DTSTART;TZID=/example.test/2005/x/America/Argentina/Buenos_Aires:20260101T100000\n" +
		"BEGIN:VALARM\nEND:VEVENT\nEND:NOTHING\n" +
		"BEGIN:VEVENT\nUID:2\nDTSTART:20260102T100000Z\nEND:VEVENT\n" +
		"BEGIN:VEVENT\nUID:3\nDTSTART:-0010102T100000Z\nEND:VEVENT\nEND:VCALENDAR\n"
	cal, err := Parse([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	if len(cal.Events) != 2 || cal.Events[0].UID != "1" || cal.Events[1].UID != "2" {
		t.Fatalf("events = %+v", cal.Events)
	}
	if got := cal.Events[0].TimeZone; got != "America/Argentina/Buenos_Aires" {
		t.Errorf("zone = %q", got)
	}
}

func TestParseFileReadsEveryObject(t *testing.T) {
	object := func(method string, uids ...string) string {
		var b strings.Builder
		b.WriteString("BEGIN:VCALENDAR\r\n")
		if method != "" {
			b.WriteString("METHOD:" + method + "\r\n")
		}
		for _, uid := range uids {
			b.WriteString("BEGIN:VEVENT\r\nUID:" + uid + "\r\nDTSTART:20261124T080000Z\r\nEND:VEVENT\r\n")
		}
		b.WriteString("END:VCALENDAR\r\n")
		return b.String()
	}
	many := make([]string, maxEvents)
	for i := range many {
		many[i] = "many"
	}
	for name, tc := range map[string]struct {
		file   string
		method string
		events int
		more   bool
	}{
		"one object per event":   {object("PUBLISH", "a") + object("PUBLISH", "b") + object("PUBLISH", "c"), "PUBLISH", 3, false},
		"an empty object first":  {object("") + object("REQUEST", "a"), "REQUEST", 1, false},
		"different methods":      {object("REQUEST", "a") + object("CANCEL", "b"), "", 2, false},
		"a full object and more": {object("", many...) + object("", "a"), "", maxEvents, true},
		"a full object alone":    {object("", many...) + object(""), "", maxEvents, false},
	} {
		cal, err := ParseFile([]byte(tc.file))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cal.Method != tc.method || len(cal.Events) != tc.events || cal.More != tc.more {
			t.Errorf("%s: method=%q events=%d more=%v", name, cal.Method, len(cal.Events), cal.More)
		}
	}
	cal, err := ParseFile([]byte(object("REQUEST", "a") + object("CANCEL", "b")))
	if err != nil || cal.Events[0].Method != "REQUEST" || cal.Events[1].Method != "CANCEL" {
		t.Fatalf("the events' own methods = %+v, %v", cal.Events, err)
	}
	if _, err := ParseFile([]byte("%PDF-1.7")); !errors.Is(err, ErrNoCalendar) {
		t.Fatalf("not a calendar: %v", err)
	}
}

// A series is read as its first date. Where the object itself says nothing
// happens then, whoever enters the event has to be told.
func TestParseFileKnowsASeriesWithoutItsFirstDate(t *testing.T) {
	series := func(extra string) string {
		return "BEGIN:VEVENT\r\nUID:weekly\r\nSUMMARY:Jour fixe\r\nDTSTART;TZID=Europe/Berlin:20270104T090000\r\n" +
			"RRULE:FREQ=WEEKLY\r\n" + extra + "END:VEVENT\r\n"
	}
	override := func(uid, recurrence, extra string) string {
		return "BEGIN:VEVENT\r\nUID:" + uid + "\r\nRECURRENCE-ID" + recurrence + "\r\nDTSTART:20270105T080000Z\r\n" + extra + "END:VEVENT\r\n"
	}
	object := func(events string) string { return "BEGIN:VCALENDAR\r\n" + events + "END:VCALENDAR\r\n" }
	for name, tc := range map[string]struct {
		file string
		gone bool
	}{
		"as it is":                    {object(series("")), false},
		"first date excluded":         {object(series("EXDATE;TZID=Europe/Berlin:20270111T090000,20270104T090000\r\n")), true},
		"another date excluded":       {object(series("EXDATE;TZID=Europe/Berlin:20270111T090000\r\n")), false},
		"first date moved":            {object(series("") + override("weekly", ";TZID=Europe/Berlin:20270104T090000", "")), true},
		"first date moved, in UTC":    {object(series("") + override("weekly", ":20270104T080000Z", "")), true},
		"first date cancelled":        {object(series("") + override("weekly", ":20270104T080000Z", "STATUS:CANCELLED\r\n")), true},
		"moved in an object before":   {object(override("weekly", ":20270104T080000Z", "")) + object(series("")), true},
		"another date moved":          {object(series("") + override("weekly", ":20270111T080000Z", "")), false},
		"first date of another moved": {object(series("") + override("other", ":20270104T080000Z", "")), false},
	} {
		cal, err := ParseFile([]byte(tc.file))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		found := false
		for _, event := range cal.Events {
			if event.Recurring {
				found = true
				if event.FirstGone != tc.gone {
					t.Errorf("%s: gone = %v", name, event.FirstGone)
				}
			} else if event.FirstGone {
				t.Errorf("%s: a single event is marked", name)
			}
		}
		if !found {
			t.Fatalf("%s: no series in %+v", name, cal.Events)
		}
	}
}
