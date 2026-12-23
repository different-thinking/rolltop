package app.rolltop.mobile

internal object NativeSharePolicy {
    fun acceptsScheme(scheme: String?): Boolean = scheme.equals("content", ignoreCase = true)

    fun shareUrl(serverOrigin: String, sessionID: String, token: String): String =
        serverOrigin.trimEnd('/') + SHARE_PATH + sessionID + "/" + token

    fun requestParts(serverOrigin: String, requestUrl: String, method: String = "GET"): List<String>? {
        if (!method.equals("GET", ignoreCase = true)) return null
        val location = RolltopPrefs.internalLocation(serverOrigin, requestUrl) ?: return null
        val path = location.substringBefore('?').substringBefore('#')
        if (!path.startsWith(SHARE_PATH)) return null
        return path.removePrefix(SHARE_PATH).split('/').takeIf { parts ->
            parts.size == 2 && parts.all { it.isNotBlank() }
        }
    }

    /** The page that shows an opened calendar file (calendarFilePath in
     * frontend/src/lib/routes.ts). */
    const val CALENDAR_FILE_PATH = "/calendar/file"

    /** locationToRemember is where the app comes back to. The page of an opened
     * file is empty once the file is gone, so the calendar stands in for it. */
    fun locationToRemember(location: String): String =
        if (location.substringBefore('?').substringBefore('#') == CALENDAR_FILE_PATH) "/calendar" else location

    private const val SHARE_PATH = "/rolltop-native-share/"
}
