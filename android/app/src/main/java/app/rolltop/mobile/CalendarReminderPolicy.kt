package app.rolltop.mobile

import org.json.JSONObject
import java.time.Duration
import java.time.Instant
import java.time.LocalDate
import java.time.OffsetDateTime
import java.time.ZoneId
import java.time.ZoneOffset
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle
import java.time.temporal.ChronoUnit
import java.util.Locale

/** One reminder from /api/notifications/calendar-reminders. */
internal data class CalendarReminder(
    val id: Long,
    val eventId: Long,
    val summary: String,
    val location: String,
    val startAt: Instant?,
    val endAt: Instant?,
    val allDay: Boolean,
    val minutesBefore: Int,
    /** When the reminder came due: the provider's minute, or the time a "Remind me later" was set for. */
    val dueAt: Instant? = null
)

/**
 * The wording and the target of a calendar reminder shown by this app. The
 * server cannot know the device's zone, so the feed carries the event's bounds
 * and the time is said here; the rules mirror `calendarReminderNotification` in
 * frontend/public/sw.js and `lib/calendarReminders.ts`, which render the same
 * reminder for a browser. Keep the three in step.
 */
internal object CalendarReminderPolicy {
    private const val MAX_TITLE_LENGTH = 110
    private const val MAX_LOCATION_LENGTH = 80

    fun parse(json: JSONObject): List<CalendarReminder> {
        val raw = json.optJSONArray("reminders") ?: return emptyList()
        val out = ArrayList<CalendarReminder>(raw.length())
        for (index in 0 until raw.length()) {
            val item = raw.optJSONObject(index) ?: continue
            val id = item.optLong("id", 0)
            val eventId = item.optLong("event_id", 0)
            if (id <= 0 || eventId <= 0) continue
            out.add(
                CalendarReminder(
                    id = id,
                    eventId = eventId,
                    summary = item.optString("summary"),
                    location = item.optString("location"),
                    startAt = instant(item.optString("start_at")),
                    endAt = instant(item.optString("end_at")),
                    allDay = item.optBoolean("all_day", false),
                    minutesBefore = item.optInt("minutes_before", 0),
                    dueAt = instant(item.optString("due_at"))
                )
            )
        }
        return out
    }

    fun title(reminder: CalendarReminder): String =
        compact(reminder.summary).take(MAX_TITLE_LENGTH).ifBlank { "Upcoming event" }

    /** How far off the event is, from the reminder's own offset rather than the clock. */
    fun lead(minutesBefore: Int, allDay: Boolean): String {
        if (allDay) {
            if (minutesBefore <= 0) return "Today"
            if (minutesBefore <= 24 * 60) return "Tomorrow"
            return "In ${(minutesBefore + 24 * 60 - 1) / (24 * 60)} days"
        }
        if (minutesBefore < 0) return "Started ${-minutesBefore} minutes ago"
        if (minutesBefore == 0) return "Starting now"
        if (minutesBefore < 60) return "Starts in $minutesBefore minutes"
        if (minutesBefore % (24 * 60) == 0) {
            val days = minutesBefore / (24 * 60)
            return if (days == 1) "Starts tomorrow" else "Starts in $days days"
        }
        if (minutesBefore % 60 == 0) {
            val hours = minutesBefore / 60
            return if (hours == 1) "Starts in 1 hour" else "Starts in $hours hours"
        }
        return "Starts in $minutesBefore minutes"
    }

    /** The second line: when, the time in the device's zone, then where. */
    fun body(reminder: CalendarReminder, zone: ZoneId, locale: Locale): String {
        val parts = mutableListOf(lead(reminder.minutesBefore, reminder.allDay))
        timeRange(reminder, zone, locale).takeIf { it.isNotBlank() }?.let(parts::add)
        compact(reminder.location).take(MAX_LOCATION_LENGTH).takeIf { it.isNotBlank() }?.let(parts::add)
        return parts.joinToString(" \u00b7 ")
    }

    fun timeRange(reminder: CalendarReminder, zone: ZoneId, locale: Locale): String {
        if (reminder.allDay) return "All day"
        val start = reminder.startAt ?: return ""
        val format = DateTimeFormatter.ofLocalizedTime(FormatStyle.SHORT).withLocale(locale).withZone(zone)
        val end = reminder.endAt
        if (end == null || !end.isAfter(start)) return format.format(start)
        return "${format.format(start)}\u2013${format.format(end)}"
    }

    /**
     * The calendar on the event's day. An all-day event is stored at midnight
     * UTC of its date and is read in UTC; a timed one falls on the device's
     * local day. The route takes any date, so this is also the week it is in.
     */
    fun dayPath(reminder: CalendarReminder, zone: ZoneId): String {
        val start = reminder.startAt ?: return "/calendar"
        val day: LocalDate = start.atZone(if (reminder.allDay) ZoneOffset.UTC else zone).toLocalDate()
        return "/calendar/$day"
    }

    /** "Remind me later": the calendar on the event with the picker up (CalendarView reads ?remind=). */
    fun remindLaterPath(reminder: CalendarReminder, zone: ZoneId): String =
        "${dayPath(reminder, zone)}?remind=${reminder.eventId}"

    /**
     * Whether a reminder read now still says something. A phone that was off
     * or offline reads every reminder that came due meanwhile in one poll, and
     * one for an event that is already over would only be noise; the feed's
     * cursor moves past it either way. An event without a readable time is
     * shown, since nothing says it is over. A reminder that came due only
     * after its event ended is shown however late it is read: only a "Remind
     * me later" can come due then, and the reader chose that time by name.
     */
    fun stillWorthShowing(reminder: CalendarReminder, now: Instant): Boolean {
        val start = reminder.startAt ?: return true
        val end = reminder.endAt?.takeIf { it.isAfter(start) } ?: start
        if (end.isAfter(now)) return true
        val due = reminder.dueAt ?: return false
        return !due.isBefore(end)
    }

    /**
     * How far back an app without a cursor asks for reminders (the feed's
     * `since`). A first read is usually the one the push of a reminder woke,
     * so a baseline at the feed's high-water mark would step over that very
     * reminder; without a working push it waits for the 15-minute poll, which
     * this covers with room to spare. What is older is mostly over, and
     * whatever of it is over is dropped by [stillWorthShowing] anyway.
     */
    val BASELINE_LOOKBACK: Duration = Duration.ofHours(1)

    /** The feed's `since` for a first read at [now], to the second as the feed records it. */
    fun baselineSince(now: Instant): String =
        now.minus(BASELINE_LOOKBACK).truncatedTo(ChronoUnit.SECONDS).toString()

    /**
     * The cursor to keep after a read and whether to announce what it handed
     * back. With a cursor this is the new-mail rule. Without one the read
     * asked for `since`, so what it handed back is new to this app; a server
     * from before `since` answers with its silent baseline (count 0), which
     * announces nothing.
     */
    fun decide(previous: NewMailCursor?, userId: Long, cursor: Long, count: Int): NewMailCursorDecision? {
        if (previous != null) return NewMailNotificationPolicy.decide(previous, userId, cursor, count)
        if (userId <= 0 || cursor < 0 || count < 0) return null
        return NewMailCursorDecision(NewMailCursor(userId, cursor), shouldNotify = count > 0)
    }

    /** One notification per event: a second reminder of the same event replaces the first. */
    fun notificationTag(eventId: Long): String = "rolltop-calendar-reminder-$eventId"

    // The server writes its own zone's offset (RFC 3339), not always "Z";
    // Instant.parse accepts only "Z" before Java 12, which older Android has.
    private fun instant(raw: String): Instant? =
        try {
            raw.takeIf { it.isNotBlank() }?.let { OffsetDateTime.parse(it).toInstant() }
        } catch (_: Exception) {
            null
        }

    private fun compact(raw: String): String = raw.trim().replace(Regex("\\s+"), " ")
}
