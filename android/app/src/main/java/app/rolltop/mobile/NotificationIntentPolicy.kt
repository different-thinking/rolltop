package app.rolltop.mobile

internal object NotificationIntentPolicy {
    const val EXTRA_TARGET_PATH = "app.rolltop.mobile.extra.TARGET_PATH"
    const val EXTRA_EXPECTED_USER_ID = "app.rolltop.mobile.extra.USER_ID"
    const val EXTRA_EXPECTED_SERVER_URL = "app.rolltop.mobile.extra.SERVER_URL"
    // The notification a notification action came from, for the activity to
    // take down: an action button does not, as a tap on the content does.
    const val EXTRA_DISMISS_TAG = "app.rolltop.mobile.extra.DISMISS_TAG"
    const val EXTRA_DISMISS_ID = "app.rolltop.mobile.extra.DISMISS_ID"

    const val NEW_MAIL_NOTIFICATION_ID = 1001
    const val SNOOZE_REMINDER_NOTIFICATION_ID = 1002
    // One notification per event, told apart by tag
    // (CalendarReminderPolicy.notificationTag) under this one id.
    const val CALENDAR_REMINDER_NOTIFICATION_ID = 1003

    /** Only this app's own calendar reminders may be taken down from an intent. */
    fun dismissible(id: Int, tag: String?): Boolean =
        id == CALENDAR_REMINDER_NOTIFICATION_ID && !tag.isNullOrBlank() && tag.startsWith("rolltop-calendar-reminder-")

    fun contextMatches(
        expectedServer: String,
        expectedUserID: Long,
        currentServer: String,
        currentUserID: Long
    ): Boolean = NotificationActionPolicy.serverMatches(expectedServer, currentServer) &&
        NotificationActionPolicy.userMatches(expectedUserID, currentUserID)
}
