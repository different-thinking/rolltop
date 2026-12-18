package app.rolltop.mobile

import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.time.Instant
import java.time.ZoneId
import java.util.Locale

class CalendarReminderPolicyTest {
    private val berlin = ZoneId.of("Europe/Berlin")
    private val newYork = ZoneId.of("America/New_York")

    private fun reminder(
        startAt: String = "2026-12-18T09:00:00Z",
        endAt: String = "2026-12-18T10:00:00Z",
        allDay: Boolean = false,
        minutesBefore: Int = 15,
        location: String = ""
    ) = CalendarReminder(
        id = 7,
        eventId = 42,
        summary = "Standup",
        location = location,
        startAt = Instant.parse(startAt),
        endAt = Instant.parse(endAt),
        allDay = allDay,
        minutesBefore = minutesBefore
    )

    @Test
    fun parseReadsTheFeedAndSkipsRowsWithoutIdentity() {
        val feed = JSONObject().put(
            "reminders",
            JSONArray()
                .put(
                    JSONObject()
                        .put("id", 3)
                        .put("event_id", 9)
                        .put("summary", "Dentist")
                        .put("location", "Hauptstraße 1")
                        // The server writes its own zone's offset, not always Z.
                        .put("start_at", "2026-12-18T10:30:00+01:00")
                        .put("end_at", "2026-12-18T11:00:00+01:00")
                        .put("all_day", false)
                        .put("minutes_before", 30)
                        .put("due_at", "2026-12-18T10:00:00+01:00")
                )
                .put(JSONObject().put("id", 0).put("event_id", 9))
                .put(JSONObject().put("id", 4).put("event_id", 0))
        )
        val parsed = CalendarReminderPolicy.parse(feed)
        assertEquals(1, parsed.size)
        assertEquals(9L, parsed[0].eventId)
        assertEquals(Instant.parse("2026-12-18T09:30:00Z"), parsed[0].startAt)
        assertEquals(30, parsed[0].minutesBefore)
        assertEquals(Instant.parse("2026-12-18T09:00:00Z"), parsed[0].dueAt)
    }

    @Test
    fun parseLeavesAnUnreadableTimeUnset() {
        val feed = JSONObject().put(
            "reminders",
            JSONArray().put(JSONObject().put("id", 1).put("event_id", 2).put("start_at", "soon"))
        )
        assertNull(CalendarReminderPolicy.parse(feed)[0].startAt)
        assertEquals("/calendar", CalendarReminderPolicy.dayPath(CalendarReminderPolicy.parse(feed)[0], berlin))
    }

    @Test
    fun leadMatchesTheBrowserWording() {
        assertEquals("Starting now", CalendarReminderPolicy.lead(0, false))
        assertEquals("Starts in 15 minutes", CalendarReminderPolicy.lead(15, false))
        assertEquals("Starts in 1 hour", CalendarReminderPolicy.lead(60, false))
        assertEquals("Starts in 2 hours", CalendarReminderPolicy.lead(120, false))
        assertEquals("Starts in 90 minutes", CalendarReminderPolicy.lead(90, false))
        assertEquals("Starts tomorrow", CalendarReminderPolicy.lead(24 * 60, false))
        assertEquals("Starts in 2 days", CalendarReminderPolicy.lead(2 * 24 * 60, false))
        assertEquals("Started 5 minutes ago", CalendarReminderPolicy.lead(-5, false))
        assertEquals("Today", CalendarReminderPolicy.lead(0, true))
        assertEquals("Tomorrow", CalendarReminderPolicy.lead(12 * 60, true))
        assertEquals("In 2 days", CalendarReminderPolicy.lead(24 * 60 + 1, true))
    }

    @Test
    fun bodySaysTheTimeInTheDevicesZone() {
        val event = reminder(location = "  Room   4 ")
        assertEquals(
            "Starts in 15 minutes \u00b7 10:00\u201311:00 \u00b7 Room 4",
            CalendarReminderPolicy.body(event, berlin, Locale.GERMANY)
        )
        assertEquals("All day", CalendarReminderPolicy.timeRange(reminder(allDay = true), berlin, Locale.GERMANY))
        assertEquals(
            "10:00",
            CalendarReminderPolicy.timeRange(reminder(endAt = "2026-12-18T09:00:00Z"), berlin, Locale.GERMANY)
        )
    }

    @Test
    fun dayPathReadsAnAllDayEventInUtcAndATimedOneLocally() {
        // 02:00 UTC is still the previous evening in New York.
        val timed = reminder(startAt = "2026-12-18T02:00:00Z", endAt = "2026-12-18T03:00:00Z")
        assertEquals("/calendar/2026-12-17", CalendarReminderPolicy.dayPath(timed, newYork))
        assertEquals("/calendar/2026-12-18", CalendarReminderPolicy.dayPath(timed, berlin))
        // An all-day event is stored at midnight UTC of its date.
        val allDay = reminder(startAt = "2026-12-18T00:00:00Z", endAt = "2026-12-19T00:00:00Z", allDay = true)
        assertEquals("/calendar/2026-12-18", CalendarReminderPolicy.dayPath(allDay, newYork))
        assertEquals("/calendar/2026-12-18?remind=42", CalendarReminderPolicy.remindLaterPath(allDay, newYork))
    }

    @Test
    fun aReminderOfAnEventAlreadyOverIsNotShown() {
        val event = reminder(startAt = "2026-12-18T09:00:00Z", endAt = "2026-12-18T10:00:00Z")
        assertTrue(CalendarReminderPolicy.stillWorthShowing(event, Instant.parse("2026-12-18T08:45:00Z")))
        // Running late into the event still reminds; the reader may be late too.
        assertTrue(CalendarReminderPolicy.stillWorthShowing(event, Instant.parse("2026-12-18T09:30:00Z")))
        assertFalse(CalendarReminderPolicy.stillWorthShowing(event, Instant.parse("2026-12-18T10:00:00Z")))
        // No end: the start is the end.
        val instant = reminder(startAt = "2026-12-18T09:00:00Z", endAt = "2026-12-18T09:00:00Z")
        assertFalse(CalendarReminderPolicy.stillWorthShowing(instant, Instant.parse("2026-12-18T09:01:00Z")))
        // An all-day event lasts until its end at midnight UTC.
        val allDay = reminder(startAt = "2026-12-18T00:00:00Z", endAt = "2026-12-19T00:00:00Z", allDay = true)
        assertTrue(CalendarReminderPolicy.stillWorthShowing(allDay, Instant.parse("2026-12-18T20:00:00Z")))
        // Nothing says an event without a time is over.
        assertTrue(CalendarReminderPolicy.stillWorthShowing(event.copy(startAt = null), Instant.parse("2027-01-01T00:00:00Z")))
        // The provider's reminder came due before the end: read afterwards, it is noise.
        val provider = event.copy(dueAt = Instant.parse("2026-12-18T08:45:00Z"))
        assertFalse(CalendarReminderPolicy.stillWorthShowing(provider, Instant.parse("2026-12-18T12:00:00Z")))
        // "Remind me later" set for after the end was asked for by name and is shown, however late.
        val putOff = event.copy(minutesBefore = -90, dueAt = Instant.parse("2026-12-18T10:30:00Z"))
        assertTrue(CalendarReminderPolicy.stillWorthShowing(putOff, Instant.parse("2026-12-18T10:30:00Z")))
        assertTrue(CalendarReminderPolicy.stillWorthShowing(putOff, Instant.parse("2026-12-19T07:00:00Z")))
    }

    @Test
    fun onlyACalendarReminderIsDismissedFromAnIntent() {
        val id = NotificationIntentPolicy.CALENDAR_REMINDER_NOTIFICATION_ID
        assertTrue(NotificationIntentPolicy.dismissible(id, CalendarReminderPolicy.notificationTag(42)))
        assertFalse(NotificationIntentPolicy.dismissible(id, null))
        assertFalse(NotificationIntentPolicy.dismissible(NotificationIntentPolicy.NEW_MAIL_NOTIFICATION_ID, "rolltop-calendar-reminder-42"))
        assertFalse(NotificationIntentPolicy.dismissible(id, "something-else"))
    }

    @Test
    fun aFirstReadStartsAnHourBackAndAnnouncesWhatItWasHanded() {
        assertEquals(
            "2026-12-18T08:30:00Z",
            CalendarReminderPolicy.baselineSince(Instant.parse("2026-12-18T09:30:00.750Z"))
        )
        // No cursor: the read asked for `since`, so what came back is new.
        val first = CalendarReminderPolicy.decide(null, 5, 40, 2)!!
        assertEquals(NewMailCursor(5, 40), first.cursor)
        assertTrue(first.shouldNotify)
        // A server without `since` answers with its silent baseline.
        assertFalse(CalendarReminderPolicy.decide(null, 5, 40, 0)!!.shouldNotify)
        assertNull(CalendarReminderPolicy.decide(null, 0, 40, 2))
        // With a cursor, the new-mail rule: another user starts silently.
        assertTrue(CalendarReminderPolicy.decide(NewMailCursor(5, 30), 5, 40, 1)!!.shouldNotify)
        assertFalse(CalendarReminderPolicy.decide(NewMailCursor(6, 30), 5, 40, 1)!!.shouldNotify)
    }

    @Test
    fun aReminderOfTheSameEventReplacesTheEarlierOne() {
        assertEquals(CalendarReminderPolicy.notificationTag(42), CalendarReminderPolicy.notificationTag(42))
        assertEquals("rolltop-calendar-reminder-42", CalendarReminderPolicy.notificationTag(42))
    }
}
