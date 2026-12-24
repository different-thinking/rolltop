package app.rolltop.mobile

import androidx.work.OneTimeWorkRequest
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class ExpeditedWorkTest {
    private fun expeditedOn(sdkInt: Int): Boolean =
        OneTimeWorkRequest.Builder(NotificationActionWorker::class.java)
            .expeditedWhereSupported(sdkInt)
            .build()
            .workSpec
            .expedited

    @Test
    fun runsAsOrdinaryWorkWhereExpeditingNeedsAForegroundService() {
        assertFalse(expeditedOn(26))
        assertFalse(expeditedOn(30))
    }

    @Test
    fun isExpeditedFromAndroid12On() {
        assertTrue(expeditedOn(31))
        assertTrue(expeditedOn(35))
    }
}
