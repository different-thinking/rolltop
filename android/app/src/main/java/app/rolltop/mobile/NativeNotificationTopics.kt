package app.rolltop.mobile

import org.json.JSONObject

/**
 * What this device announces: mail (new mail and snoozed mail coming back) and
 * calendar reminders, switched independently -- the same two switches a
 * browser has (frontend/src/lib/notificationTopics.ts), held on the device
 * instead of in localStorage.
 *
 * A topic that is off still has its feed read: the cursor moves past what
 * arrived meanwhile without announcing it, so switching the topic back on
 * does not replay everything since it was switched off. The new-mail cursor is
 * also what names the signed-in user to the push registration
 * (NativePushStore.expectedInstance) and to a notification's tap
 * (MainActivity), so it has to stay current whatever the reader chose.
 */
internal data class NativeNotificationTopics(val mail: Boolean, val calendar: Boolean) {
    val any: Boolean get() = mail || calendar

    /** The `topics` field of a push subscription upload. */
    fun toJSON(): JSONObject = JSONObject().apply {
        put("mail", mail)
        put("calendar", calendar)
    }

    companion object {
        /**
         * Reads the topics a page sends over the bridge. A missing field keeps
         * the current value rather than reading as off, so a page that names
         * one topic cannot switch the other off by leaving it out.
         */
        fun fromJSON(value: JSONObject?, current: NativeNotificationTopics): NativeNotificationTopics? {
            if (value == null) return null
            val mail = if (value.has("mail")) value.opt("mail") as? Boolean ?: return null else current.mail
            val calendar = if (value.has("calendar")) value.opt("calendar") as? Boolean ?: return null else current.calendar
            return NativeNotificationTopics(mail, calendar)
        }
    }
}
