package com.dobby.presentation

/**
 * Ownership of notification 101, independent of Restore warning presentation.
 * The service calls this under its monitor, and sends JNI commands outside it.
 */
class ForegroundOwnership {
    class Preparation internal constructor()
    class Submission internal constructor()

    // Start replies and Snapshot use the logical generation, unlike tunnel callbacks.
    data class Accepted(val sessionId: String, val generation: Long, val sequence: Long)

    enum class Removal { FOREGROUND_ONLY, STOP_SERVICE }

    private val preparations = mutableSetOf<Preparation>()
    private val submissions = mutableSetOf<Submission>()
    private val accepted = mutableMapOf<Submission, Accepted>()
    private var removal: Removal? = null
    private var retryRemovalPending = false
    private var startAcceptedDuringRestore = false
    private var observation: Observation? = null

    private data class Observation(val owner: Accepted, val terminal: Boolean, val restorePending: Boolean)

    private fun Accepted.covers(owner: Accepted): Boolean =
        sessionId == owner.sessionId && generation >= owner.generation && sequence >= owner.sequence

    fun prepare(): Preparation = Preparation().also { preparations.add(it) }

    fun cancel(preparation: Preparation) { preparations.remove(preparation) }

    fun finishPrepareCommand(preparation: Preparation, removeIfUnused: Boolean) {
        if (preparations.remove(preparation) && removeIfUnused && removal == null) {
            removal = Removal.FOREGROUND_ONLY
        }
    }

    fun submit(preparation: Preparation?): Submission? {
        if (preparation != null && !preparations.remove(preparation)) return null
        return Submission().also { submissions.add(it) }
    }

    fun complete(submission: Submission, owner: Accepted?) {
        if (!submissions.remove(submission) || owner == null) return
        startAcceptedDuringRestore = true
        // A successful Start supersedes any earlier request to stop the service.
        removal = null
        retryRemovalPending = false
        if (observation?.owner?.sessionId != owner.sessionId) observation = null
        val latest = observation
        if (latest?.terminal == true && latest.owner.covers(owner)) {
            // The terminal state can reach Android before the JNI Start reply.
            tunnelReleased()
        } else {
            accepted[submission] = owner
        }
    }

    fun beginRestore() {
        startAcceptedDuringRestore = accepted.isNotEmpty()
        // The newly admitted Restore replaces cleanup deferred by a previous Restore.
        removal = null
        retryRemovalPending = false
    }

    fun restoreFinishedWithoutTunnel(resourcesHeld: Boolean) {
        removal = if (startAcceptedDuringRestore || resourcesHeld) {
            Removal.FOREGROUND_ONLY
        } else {
            Removal.STOP_SERVICE
        }
    }

    fun observeSnapshot(
        state: Accepted,
        terminal: Boolean,
        restorePending: Boolean = false,
        ownsDescriptor: Boolean = !terminal,
        ownsReleasedDescriptor: Boolean = false,
    ) {
        val latest = observation?.owner
        if (latest?.sessionId == state.sessionId && !state.covers(latest)) return
        if (accepted.isNotEmpty() && accepted.values.none { it.sessionId == state.sessionId }) return
        observation = Observation(state, terminal, restorePending)
        if (!terminal && !ownsDescriptor) return
        val removed = accepted.values.removeAll { state.covers(it) }
        // The connected Snapshot may have handed ownership to the descriptor
        // earlier, leaving no accepted Start to retire when cleanup finishes.
        val released = ownsReleasedDescriptor && latest?.sessionId == state.sessionId && !restorePending
        if (terminal && (removed || released)) tunnelReleased()
    }

    fun tunnelReleased() {
        if (removal == null) removal = Removal.FOREGROUND_ONLY
    }

    fun requestRetryForegroundRemoval(): Boolean {
        if (removal == Removal.STOP_SERVICE) return false
        retryRemovalPending = true
        return true
    }

    fun keepPreparedForeground() { retryRemovalPending = false }

    fun takeRemoval(restorePending: Boolean, resourcesHeld: Boolean): Removal? {
        if (restorePending || resourcesHeld || preparations.isNotEmpty() ||
            submissions.isNotEmpty() || accepted.isNotEmpty()) return null
        return (removal ?: Removal.FOREGROUND_ONLY.takeIf { retryRemovalPending }).also {
            removal = null
            retryRemovalPending = false
        }
    }

    val restorePending: Boolean get() = observation?.restorePending == true
    val hasConfirmedStop: Boolean get() = observation?.terminal == true && !hasSubmittedStart
    val hasAcceptedStart: Boolean get() = accepted.isNotEmpty()
    val hasSubmittedStart: Boolean get() = submissions.isNotEmpty() || hasAcceptedStart
}
