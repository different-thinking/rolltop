package app.rolltop.mobile

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class NativeNotificationTopicsTest {
    private val both = NativeNotificationTopics(mail = true, calendar = true)

    @Test
    fun aPageNamingOneTopicLeavesTheOtherAsItWas() {
        val next = NativeNotificationTopics.fromJSON(JSONObject().put("mail", false), both)
        assertEquals(NativeNotificationTopics(mail = false, calendar = true), next)
    }

    @Test
    fun aMalformedChoiceIsRefusedRatherThanReadAsOff() {
        assertNull(NativeNotificationTopics.fromJSON(null, both))
        assertNull(NativeNotificationTopics.fromJSON(JSONObject().put("mail", "no"), both))
        assertNull(NativeNotificationTopics.fromJSON(JSONObject().put("calendar", 0), both))
    }

    @Test
    fun theUploadNamesBothTopics() {
        val json = NativeNotificationTopics(mail = false, calendar = true).toJSON()
        assertFalse(json.getBoolean("mail"))
        assertTrue(json.getBoolean("calendar"))
        assertFalse(NativeNotificationTopics(mail = false, calendar = false).any)
        assertTrue(both.any)
    }
}
