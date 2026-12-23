package app.rolltop.mobile

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class NavigationIntentPolicyTest {
    @Test
    fun aNewIntentIsFollowed() {
        assertFalse(NavigationIntentPolicy.followedBefore(null, launchedFromHistory = false))
    }

    @Test
    fun anIntentIsFollowedOnce() {
        assertTrue(NavigationIntentPolicy.followedBefore(true, launchedFromHistory = false))
        assertTrue(NavigationIntentPolicy.followedBefore(null, launchedFromHistory = true))
    }

    @Test
    fun anIntentStillWaitingForTheServerFormIsKept() {
        assertFalse(NavigationIntentPolicy.followedBefore(false, launchedFromHistory = true))
    }
}
