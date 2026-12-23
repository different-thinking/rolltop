package app.rolltop.mobile

internal object NavigationIntentPolicy {
    /** followedBefore says whether the intent an activity is created with has
     * already been acted on. An activity that comes back knows it from its saved
     * state. One started anew from the list of recent apps has none, and is
     * handed the intent of a task the reader had finished with. */
    fun followedBefore(savedConsumed: Boolean?, launchedFromHistory: Boolean): Boolean =
        savedConsumed ?: launchedFromHistory
}
