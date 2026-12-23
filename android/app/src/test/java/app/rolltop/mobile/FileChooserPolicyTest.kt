package app.rolltop.mobile

import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

class FileChooserPolicyTest {
    @Test
    fun anExtensionAsksForAnyFile() {
        assertTrue(FileChooserPolicy.asksForAnyFile(arrayOf(".ics", "text/calendar")))
        assertTrue(FileChooserPolicy.asksForAnyFile(arrayOf("text/vcard, .vcf")))
    }

    @Test
    fun mediaTypesKeepTheirFilter() {
        assertFalse(FileChooserPolicy.asksForAnyFile(arrayOf("image/*", "video/*")))
        assertFalse(FileChooserPolicy.asksForAnyFile(arrayOf("")))
        assertFalse(FileChooserPolicy.asksForAnyFile(null))
    }
}
