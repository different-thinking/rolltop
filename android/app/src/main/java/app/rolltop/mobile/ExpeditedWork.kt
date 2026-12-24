package app.rolltop.mobile

import android.os.Build
import androidx.work.OneTimeWorkRequest
import androidx.work.OutOfQuotaPolicy

/**
 * Asks for work to run at once, where Android can do that without a foreground
 * service. Below Android 12 WorkManager starts one instead and needs a
 * notification for it from the worker (`getForegroundInfo`); without that the
 * work fails before it starts. These are requests of a second or two, so older
 * versions run them as ordinary work rather than flash a notification.
 */
internal fun OneTimeWorkRequest.Builder.expeditedWhereSupported(
    sdkInt: Int = Build.VERSION.SDK_INT
): OneTimeWorkRequest.Builder =
    if (sdkInt >= Build.VERSION_CODES.S) {
        setExpedited(OutOfQuotaPolicy.RUN_AS_NON_EXPEDITED_WORK_REQUEST)
    } else {
        this
    }
