package app.rolltop.mobile

internal object FileChooserPolicy {
    /** asksForAnyFile says whether the picker has to offer every file. A page may
     * accept files by their extension, and Android's picker filters by media type
     * alone: an .ics that some app stored without a calendar type would be greyed
     * out. The page checks what it is given either way. */
    fun asksForAnyFile(acceptTypes: Array<String>?): Boolean =
        acceptTypes.orEmpty().flatMap { it.split(',') }.any { it.trim().startsWith(".") }
}
