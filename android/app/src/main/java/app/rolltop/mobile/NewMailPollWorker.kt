package app.rolltop.mobile

import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import androidx.core.app.NotificationCompat
import androidx.work.Constraints
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequest
import androidx.work.OutOfQuotaPolicy
import androidx.work.PeriodicWorkRequest
import androidx.work.WorkManager
import androidx.work.Worker
import androidx.work.WorkerParameters
import org.json.JSONObject
import java.net.URLEncoder
import java.nio.charset.StandardCharsets
import java.time.Instant
import java.time.ZoneId
import java.util.Locale
import java.util.concurrent.TimeUnit

internal data class NewMailPollResult(
    val userId: Long = 0,
    val authenticated: Boolean = false,
    val shouldRetry: Boolean = false,
    // A feed worth reading again later that a push registration need not wait
    // for: the calendar feed takes its own baseline on its first good read.
    val retryLater: Boolean = false
)

class NewMailPollWorker(context: Context, params: WorkerParameters) : Worker(context, params) {
    override fun doWork(): Result {
        val result = synchronized(POLL_LOCK) {
            pollNotifications(applicationContext)
        }
        val retry = result.shouldRetry || result.retryLater
        return if (retry && runAttemptCount < MAX_RETRY_ATTEMPTS) Result.retry() else Result.success()
    }

    companion object {
        private const val UNIQUE_WORK_NAME = "rolltop-new-mail-poll"
        private const val UNIQUE_IMMEDIATE_WORK_NAME = "rolltop-new-mail-immediate"
        private const val MAX_RETRY_ATTEMPTS = 3
        private val POLL_LOCK = Any()

        fun schedule(context: Context) {
            if (PwaHandoff.isWidgetHost(context)) {
                WorkManager.getInstance(context).cancelUniqueWork(UNIQUE_WORK_NAME)
                return
            }
            val constraints = Constraints.Builder()
                .setRequiredNetworkType(NetworkType.CONNECTED)
                .build()
            val request = PeriodicWorkRequest.Builder(
                NewMailPollWorker::class.java,
                15,
                TimeUnit.MINUTES
            )
                .setInitialDelay(1, TimeUnit.MINUTES)
                .setConstraints(constraints)
                .build()
            WorkManager.getInstance(context).enqueueUniquePeriodicWork(
                UNIQUE_WORK_NAME,
                ExistingPeriodicWorkPolicy.UPDATE,
                request
            )
        }

        fun enqueueImmediate(context: Context) {
            val constraints = Constraints.Builder()
                .setRequiredNetworkType(NetworkType.CONNECTED)
                .build()
            val request = OneTimeWorkRequest.Builder(NewMailPollWorker::class.java)
                .setConstraints(constraints)
                .setExpedited(OutOfQuotaPolicy.RUN_AS_NON_EXPEDITED_WORK_REQUEST)
                .build()
            WorkManager.getInstance(context).enqueueUniqueWork(
                UNIQUE_IMMEDIATE_WORK_NAME,
                ExistingWorkPolicy.APPEND_OR_REPLACE,
                request
            )
        }

        internal fun prepareForPushRegistration(context: Context): NewMailPollResult =
            synchronized(POLL_LOCK) { pollNotifications(context) }

        private fun pollNotifications(context: Context): NewMailPollResult {
            // With the server's PWA installed the PWA notifies, and announcing
            // the same mail from here as well would say everything twice. Every
            // poll comes through here -- the periodic one, one a push asked
            // for, and the baseline a push subscription takes on every start
            // (prepareForPushRegistration) -- so this is the one gate; and
            // answering "not signed in" keeps a subscription made before the
            // PWA was installed from being uploaded again.
            if (PwaHandoff.isWidgetHost(context)) return NewMailPollResult()
            // Every feed is read whatever the reader chose, and a topic that is
            // off only keeps its cursor moving (NativeNotificationTopics): the
            // new-mail cursor is what names the signed-in user to the push
            // registration, and a cursor left behind would replay everything
            // the moment its topic is switched back on.
            val topics = RolltopPrefs.notificationTopics(context)
            val mail = NewMailPoller.poll(context, announce = topics.mail)
            val reminders = SnoozeReminderPoller.poll(context, announce = topics.mail)
            val calendar = CalendarReminderPoller.poll(context, announce = topics.calendar)
            // A calendar feed that fails does not hold up the push
            // registration (prepareForPushRegistration): mail would stop
            // arriving over one broken feed, and a calendar cursor that is
            // still missing takes its baseline on the next good read anyway.
            return NewMailPollResult(
                userId = listOf(mail, reminders, calendar).map { it.userId }.firstOrNull { it > 0 } ?: 0,
                authenticated = mail.authenticated || reminders.authenticated || calendar.authenticated,
                shouldRetry = mail.shouldRetry || reminders.shouldRetry,
                retryLater = calendar.shouldRetry
            )
        }

    }
}

private object SnoozeReminderPoller {
    private const val OPEN_REQUEST_CODE = 200
    private const val MARK_READ_REQUEST_CODE = 210
    private const val REPLY_REQUEST_CODE = 220
    private const val MAX_NOTIFICATION_LINES = 5
    private const val MAX_TEXT_LENGTH = 120

    fun poll(context: Context, announce: Boolean): NewMailPollResult {
        val base = RolltopPrefs.serverUrl(context)
        if (base.isBlank()) return NewMailPollResult()
        val previous = RolltopPrefs.reminderCursor(context)
        val path = if (previous == null) {
            "/api/notifications/reminders"
        } else {
            "/api/notifications/reminders?after=${previous.eventId}"
        }
        val response = HttpJson.getResponse(context, "$base$path")
            ?: return NewMailPollResult(shouldRetry = true)
        if (response.statusCode == 401 || response.statusCode == 403) return NewMailPollResult()
        if (response.statusCode == 404) return NewMailPollResult()
        if (NativePushPolicy.uploadResult(response.statusCode) == PushUploadResult.RETRY) {
            return NewMailPollResult(shouldRetry = true)
        }
        if (response.statusCode !in 200..299) return NewMailPollResult()
        val json = response.body ?: return NewMailPollResult(shouldRetry = true)
        val userId = json.optLong("user_id", 0)
        val cursor = json.optLong("cursor", -1)
        val count = json.optInt("count", 0)
        val decision = NewMailNotificationPolicy.decide(previous, userId, cursor, count)
            ?: return NewMailPollResult()
        if (!decision.shouldNotify || !announce) {
            return if (RolltopPrefs.setReminderCursor(context, decision.cursor.userId, decision.cursor.eventId)) {
                NewMailPollResult(userId, authenticated = true)
            } else {
                NewMailPollResult(shouldRetry = true)
            }
        }
        val reminders = reminders(json)
        prewarm(context, count, reminders)
        if (!RolltopPrefs.setReminderCursor(context, decision.cursor.userId, decision.cursor.eventId)) {
            return NewMailPollResult(shouldRetry = true)
        }
        showNotification(context, userId, count, reminders)
        return NewMailPollResult(userId, authenticated = true)
    }

    private fun reminders(json: JSONObject): List<SnoozeReminder> {
        val raw = json.optJSONArray("reminders") ?: return emptyList()
        val out = ArrayList<SnoozeReminder>(raw.length())
        for (index in 0 until raw.length()) {
            val item = raw.optJSONObject(index) ?: continue
            val eventId = item.optLong("id", 0)
            val messageId = item.optLong("message_id", 0)
            if (eventId <= 0 || messageId <= 0) continue
            out.add(SnoozeReminder(eventId, messageId, item.optString("from"), item.optString("subject")))
        }
        return out
    }

    private fun prewarm(context: Context, count: Int, reminders: List<SnoozeReminder>) {
        val path = if (count == 1 && reminders.size == 1) {
            "/api/messages/${reminders[0].messageId}/prefetch"
        } else {
            "/api/mail?page=1"
        }
        HttpJson.get(context, RolltopPrefs.buildUrl(context, path), 1_500, 2_500)
    }

    private fun showNotification(context: Context, userId: Long, count: Int, reminders: List<SnoozeReminder>) {
        NotificationChannels.ensure(context)
        val single = count == 1 && reminders.size == 1
        val targetPath = if (single) {
            val back = URLEncoder.encode("/mail", StandardCharsets.UTF_8.name())
            "/messages/${reminders[0].messageId}?back=$back"
        } else {
            "/mail"
        }
        val openIntent = PendingIntent.getActivity(
            context,
            OPEN_REQUEST_CODE,
            notificationActivityIntent(context, targetPath, userId),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val builder = NotificationCompat.Builder(context, NotificationChannels.MAIL)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentIntent(openIntent)
            .setAutoCancel(true)
            .setCategory(NotificationCompat.CATEGORY_REMINDER)
            .setVisibility(NotificationCompat.VISIBILITY_PRIVATE)
            .setNumber(count)

        val messageIDs = reminders.map { it.messageId }.filter { it > 0 }.distinct().toLongArray()
        if (messageIDs.isNotEmpty() && NotificationActionPolicy.includesEveryNotifiedMessage(count, reminders.size)) {
            val markReadIntent = PendingIntent.getBroadcast(
                context,
                MARK_READ_REQUEST_CODE,
                Intent(context, NotificationActionReceiver::class.java)
                    .setAction(NotificationActionReceiver.ACTION_MARK_READ)
                    .putExtra(NotificationActionReceiver.EXTRA_MESSAGE_IDS, messageIDs)
                    .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_USER_ID, userId)
                    .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_SERVER_URL, RolltopPrefs.serverUrl(context))
                    .putExtra(
                        NotificationActionReceiver.EXTRA_NOTIFICATION_ID,
                        NotificationIntentPolicy.SNOOZE_REMINDER_NOTIFICATION_ID
                    ),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
            builder.addAction(
                R.drawable.ic_notification,
                context.getString(R.string.notification_action_mark_read),
                markReadIntent
            )
        }
        if (single) {
            val reminder = reminders[0]
            val sender = compactSender(reminder.from)
            val subject = compactSubject(reminder.subject)
            builder.setContentTitle(context.getString(R.string.notification_reminder_title, sender))
                .setContentText(subject)
                .setStyle(NotificationCompat.BigTextStyle().bigText(subject))
            val replyIntent = PendingIntent.getActivity(
                context,
                REPLY_REQUEST_CODE,
                notificationActivityIntent(context, "/compose?reply=${reminder.messageId}", userId),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
            builder.addAction(
                R.drawable.ic_notification,
                context.getString(R.string.notification_action_reply),
                replyIntent
            )
        } else {
            val shown = reminders.takeLast(MAX_NOTIFICATION_LINES)
            val style = NotificationCompat.InboxStyle()
                .setBigContentTitle(context.getString(R.string.notification_reminders_title, count))
            shown.forEach { style.addLine("${compactSender(it.from)}: ${compactSubject(it.subject)}") }
            if (count > shown.size) style.setSummaryText("${count - shown.size} more")
            builder.setContentTitle(context.getString(R.string.notification_reminders_title, count))
                .setContentText(shown.takeLast(2).joinToString(", ") { compactSender(it.from) })
                .setStyle(style)
        }
        try {
            context.getSystemService(NotificationManager::class.java)
                .notify(NotificationIntentPolicy.SNOOZE_REMINDER_NOTIFICATION_ID, builder.build())
        } catch (_: SecurityException) {
            // Android 13+ can revoke notification permission between polling and posting.
        }
    }

    private fun compactSender(raw: String): String {
        val compact = raw.trim().replace(Regex("\\s+"), " ")
        var value = compact.substringBefore('<').trim().trim('"')
        if (value.isBlank()) value = compact.substringAfter('<', compact).substringBefore('>').trim()
        if ('@' in value) value = value.substringBefore('@')
        return value.ifBlank { "Message" }.take(MAX_TEXT_LENGTH)
    }

    private fun compactSubject(raw: String): String = raw.trim().replace(Regex("\\s+"), " ")
        .ifBlank { "(No subject)" }
        .take(MAX_TEXT_LENGTH)

    private data class SnoozeReminder(
        val eventId: Long,
        val messageId: Long,
        val from: String,
        val subject: String
    )
}

/**
 * Calendar reminders that came due, read from the feed the browser without
 * push reads too (/api/notifications/calendar-reminders). The server records a
 * reminder once per event, start and offset; this shows one notification per
 * event, replacing an earlier reminder of the same event.
 */
internal object CalendarReminderPoller {
    fun poll(context: Context, announce: Boolean): NewMailPollResult {
        val base = RolltopPrefs.serverUrl(context)
        if (base.isBlank()) return NewMailPollResult()
        val previous = RolltopPrefs.calendarReminderCursor(context)
        val path = if (previous == null) {
            // Not the high-water mark: the read that finds no cursor is usually
            // the one a reminder's push woke, and that reminder is past it.
            val since = URLEncoder.encode(CalendarReminderPolicy.baselineSince(Instant.now()), StandardCharsets.UTF_8.name())
            "/api/notifications/calendar-reminders?since=$since"
        } else {
            "/api/notifications/calendar-reminders?after=${previous.eventId}"
        }
        val response = HttpJson.getResponse(context, "$base$path")
            ?: return NewMailPollResult(shouldRetry = true)
        if (response.statusCode == 401 || response.statusCode == 403) return NewMailPollResult()
        // A server from before calendar reminders has no feed to read.
        if (response.statusCode == 404) return NewMailPollResult()
        if (NativePushPolicy.uploadResult(response.statusCode) == PushUploadResult.RETRY) {
            return NewMailPollResult(shouldRetry = true)
        }
        if (response.statusCode !in 200..299) return NewMailPollResult()
        val json = response.body ?: return NewMailPollResult(shouldRetry = true)
        val userId = json.optLong("user_id", 0)
        val cursor = json.optLong("cursor", -1)
        val count = json.optInt("count", 0)
        val decision = CalendarReminderPolicy.decide(previous, userId, cursor, count)
            ?: return NewMailPollResult()
        val reminders = if (decision.shouldNotify && announce) CalendarReminderPolicy.parse(json) else emptyList()
        // Persist before posting so a restarted worker cannot remind twice.
        if (!RolltopPrefs.setCalendarReminderCursor(context, decision.cursor.userId, decision.cursor.eventId)) {
            return NewMailPollResult(shouldRetry = true)
        }
        if (reminders.isNotEmpty()) {
            // The feed is oldest first; the last reminder of an event is the one
            // to show. A phone that was off or offline reads a backlog at once,
            // and a reminder of an event that is already over is not one.
            val zone = ZoneId.systemDefault()
            val locale = Locale.getDefault()
            val now = Instant.now()
            reminders.associateBy { it.eventId }.values
                .filter { CalendarReminderPolicy.stillWorthShowing(it, now) }
                .forEach { show(context, userId, it, zone, locale) }
        }
        return NewMailPollResult(userId, authenticated = true)
    }

    /** Takes down every calendar reminder this app shows: sign-out, or another user. */
    fun cancelAll(context: Context) {
        val manager = context.getSystemService(NotificationManager::class.java) ?: return
        try {
            manager.activeNotifications
                .filter { it.id == NotificationIntentPolicy.CALENDAR_REMINDER_NOTIFICATION_ID }
                .forEach { manager.cancel(it.tag, it.id) }
        } catch (_: Exception) {
            // Nothing to take down that the system will still show.
        }
    }

    private fun show(context: Context, userId: Long, reminder: CalendarReminder, zone: ZoneId, locale: Locale) {
        NotificationChannels.ensure(context)
        val tag = CalendarReminderPolicy.notificationTag(reminder.eventId)
        val openIntent = PendingIntent.getActivity(
            context,
            requestCode("open", reminder.eventId),
            notificationActivityIntent(context, CalendarReminderPolicy.dayPath(reminder, zone), userId),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        // An action, unlike a tap on the notification, does not take the
        // notification down; the activity does, from these extras.
        val laterIntent = PendingIntent.getActivity(
            context,
            requestCode("later", reminder.eventId),
            notificationActivityIntent(context, CalendarReminderPolicy.remindLaterPath(reminder, zone), userId)
                .putExtra(NotificationIntentPolicy.EXTRA_DISMISS_TAG, tag)
                .putExtra(NotificationIntentPolicy.EXTRA_DISMISS_ID, NotificationIntentPolicy.CALENDAR_REMINDER_NOTIFICATION_ID),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val body = CalendarReminderPolicy.body(reminder, zone, locale)
        val builder = NotificationCompat.Builder(context, NotificationChannels.CALENDAR)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(CalendarReminderPolicy.title(reminder))
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setContentIntent(openIntent)
            .setAutoCancel(true)
            .setCategory(NotificationCompat.CATEGORY_EVENT)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setVisibility(NotificationCompat.VISIBILITY_PRIVATE)
            .addAction(
                R.drawable.ic_notification,
                context.getString(R.string.notification_action_remind_later),
                laterIntent
            )
        try {
            context.getSystemService(NotificationManager::class.java)
                .notify(tag, NotificationIntentPolicy.CALENDAR_REMINDER_NOTIFICATION_ID, builder.build())
        } catch (_: SecurityException) {
            // Android 13+ can revoke notification permission between polling and posting.
        }
    }

    // A pending intent is told apart by its request code; one shared by every
    // event would point each reminder's tap at the event shown last.
    private fun requestCode(kind: String, eventId: Long): Int = "calendar-$kind-$eventId".hashCode()
}

private object NewMailPoller {
    private const val NOTIFICATION_REQUEST_CODE = 100
    private const val MARK_READ_REQUEST_CODE = 110
    private const val REPLY_REQUEST_CODE = 120
    private const val MAX_NOTIFICATION_LINES = 5
    private const val MAX_TEXT_LENGTH = 120
    private const val PREWARM_CONNECT_TIMEOUT_MILLIS = 1_500
    private const val PREWARM_READ_TIMEOUT_MILLIS = 2_500

    fun poll(context: Context, announce: Boolean): NewMailPollResult {
        val base = RolltopPrefs.serverUrl(context)
        if (base.isBlank()) return NewMailPollResult()
        val previous = RolltopPrefs.newMailCursor(context)
        val path = if (previous == null) {
            "/api/notifications/new-mail"
        } else {
            "/api/notifications/new-mail?after=${previous.eventId}"
        }
        val response = HttpJson.getResponse(context, "$base$path")
            ?: return NewMailPollResult(shouldRetry = true)
        if (response.statusCode == 401 || response.statusCode == 403) return NewMailPollResult()
        if (NativePushPolicy.uploadResult(response.statusCode) == PushUploadResult.RETRY) {
            return NewMailPollResult(shouldRetry = true)
        }
        if (response.statusCode !in 200..299) return NewMailPollResult()
        val json = response.body ?: return NewMailPollResult(shouldRetry = true)
        val userId = json.optLong("user_id", 0)
        val cursor = json.optLong("cursor", -1)
        val count = json.optInt("count", 0)
        val decision = NewMailNotificationPolicy.decide(previous, userId, cursor, count)
            ?: return NewMailPollResult()
        if (!decision.shouldNotify || !announce) {
            return if (RolltopPrefs.setNewMailCursor(context, decision.cursor.userId, decision.cursor.eventId)) {
                NewMailPollResult(userId, authenticated = true)
            } else {
                NewMailPollResult(shouldRetry = true)
            }
        }

        val messages = newMailMessages(json)
        prewarm(context, count, messages)
        // Persist immediately before posting so a restarted worker cannot replay the alert.
        if (!RolltopPrefs.setNewMailCursor(context, decision.cursor.userId, decision.cursor.eventId)) {
            return NewMailPollResult(shouldRetry = true)
        }
        showNotification(context, userId, count, messages)
        return NewMailPollResult(userId, authenticated = true)
    }

    private fun prewarm(context: Context, count: Int, messages: List<NewMailMessage>) {
        val single = count == 1 && messages.size == 1
        val path = if (single) "/api/messages/${messages[0].messageId}/prefetch" else "/api/mail?page=1"
        HttpJson.get(
            context,
            RolltopPrefs.buildUrl(context, path),
            connectTimeoutMillis = PREWARM_CONNECT_TIMEOUT_MILLIS,
            readTimeoutMillis = PREWARM_READ_TIMEOUT_MILLIS
        )
    }

    private fun newMailMessages(json: JSONObject): List<NewMailMessage> {
        val raw = json.optJSONArray("messages") ?: return emptyList()
        val messages = ArrayList<NewMailMessage>(raw.length())
        for (index in 0 until raw.length()) {
            val item = raw.optJSONObject(index) ?: continue
            val eventId = item.optLong("event_id", 0)
            val messageId = item.optLong("message_id", 0)
            if (eventId <= 0 || messageId <= 0) continue
            messages.add(NewMailMessage(eventId, messageId, item.optString("from_addr"), item.optString("subject")))
        }
        return messages
    }

    private fun showNotification(context: Context, userId: Long, count: Int, messages: List<NewMailMessage>) {
        NotificationChannels.ensure(context)
        val single = count == 1 && messages.size == 1
        val targetPath = if (single) {
            val back = URLEncoder.encode("/mail", StandardCharsets.UTF_8.name())
            "/messages/${messages[0].messageId}?back=$back"
        } else {
            "/mail"
        }
        val openIntent = PendingIntent.getActivity(
            context,
            NOTIFICATION_REQUEST_CODE,
            notificationActivityIntent(context, targetPath, userId),
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )
        val builder = NotificationCompat.Builder(context, NotificationChannels.MAIL)
            .setSmallIcon(R.drawable.ic_notification)
            .setContentIntent(openIntent)
            .setAutoCancel(true)
            .setCategory(NotificationCompat.CATEGORY_EMAIL)
            .setVisibility(NotificationCompat.VISIBILITY_PRIVATE)
            .setNumber(count)

        val messageIDs = messages.map { it.messageId }.filter { it > 0 }.distinct().toLongArray()
        if (messageIDs.isNotEmpty() && NotificationActionPolicy.includesEveryNotifiedMessage(count, messages.size)) {
            val markReadIntent = PendingIntent.getBroadcast(
                context,
                MARK_READ_REQUEST_CODE,
                Intent(context, NotificationActionReceiver::class.java)
                    .setAction(NotificationActionReceiver.ACTION_MARK_READ)
                    .putExtra(NotificationActionReceiver.EXTRA_MESSAGE_IDS, messageIDs)
                    .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_USER_ID, userId)
                    .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_SERVER_URL, RolltopPrefs.serverUrl(context))
                    .putExtra(
                        NotificationActionReceiver.EXTRA_NOTIFICATION_ID,
                        NotificationIntentPolicy.NEW_MAIL_NOTIFICATION_ID
                    ),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
            builder.addAction(
                R.drawable.ic_notification,
                context.getString(R.string.notification_action_mark_read),
                markReadIntent
            )
        }

        if (single) {
            val message = messages[0]
            val sender = notificationSender(message.from)
            val subject = notificationSubject(message.subject)
            builder.setContentTitle(sender).setContentText(subject)
                .setStyle(NotificationCompat.BigTextStyle().bigText(subject))
            val replyIntent = PendingIntent.getActivity(
                context,
                REPLY_REQUEST_CODE,
                notificationActivityIntent(context, "/compose?reply=${message.messageId}", userId),
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
            builder.addAction(
                R.drawable.ic_notification,
                context.getString(R.string.notification_action_reply),
                replyIntent
            )
        } else {
            val shown = messages.takeLast(MAX_NOTIFICATION_LINES)
            val style = NotificationCompat.InboxStyle().setBigContentTitle("$count new messages")
            for (message in shown) {
                style.addLine("${notificationSender(message.from)}: ${notificationSubject(message.subject)}")
            }
            if (count > shown.size) style.setSummaryText("${count - shown.size} more")
            builder.setContentTitle("$count new messages")
                .setContentText(multipleNotificationSummary(shown))
                .setStyle(style)
        }
        try {
            context.getSystemService(NotificationManager::class.java)
                .notify(NotificationIntentPolicy.NEW_MAIL_NOTIFICATION_ID, builder.build())
        } catch (_: SecurityException) {
            // Android 13+ can revoke notification permission between polling and posting.
        }
    }

    private fun multipleNotificationSummary(messages: List<NewMailMessage>): String {
        if (messages.isEmpty()) return "Open All Mail"
        return messages.takeLast(2).joinToString(", ") { notificationSender(it.from) }
    }

    private fun notificationSender(raw: String): String {
        val compact = raw.trim().replace(Regex("\\s+"), " ")
        var value = compact.substringBefore('<').trim().trim('"')
        if (value.isBlank()) value = compact.substringAfter('<', compact).substringBefore('>').trim()
        if ('@' in value) value = value.substringBefore('@')
        return value.ifBlank { "New message" }.take(MAX_TEXT_LENGTH)
    }

    private fun notificationSubject(raw: String): String {
        val compact = raw.trim().replace(Regex("\\s+"), " ")
        return compact.ifBlank { "(No subject)" }.take(MAX_TEXT_LENGTH)
    }

    private data class NewMailMessage(
        val eventId: Long,
        val messageId: Long,
        val from: String,
        val subject: String
    )
}

private fun notificationActivityIntent(context: Context, targetPath: String, userId: Long): Intent =
    Intent(context, MainActivity::class.java)
        .putExtra(NotificationIntentPolicy.EXTRA_TARGET_PATH, targetPath)
        .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_USER_ID, userId)
        .putExtra(NotificationIntentPolicy.EXTRA_EXPECTED_SERVER_URL, RolltopPrefs.serverUrl(context))
        .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
