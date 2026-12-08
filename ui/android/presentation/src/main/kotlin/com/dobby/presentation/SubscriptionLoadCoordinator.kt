package com.dobby.presentation

enum class LoadTrigger(val delayMillis: Long) {
    TYPED(400),
    PASTE(0),
    IMPORT(0),
    RETRY(0),
    RESTORE(0),
}

data class SubscriptionRequest(val source: String, val revision: Long)

/**
 * Owns the UI's debounce and serial latest-request queue. The platform supplies
 * its timer and starts the returned request through the existing Go boundary.
 */
class SubscriptionLoadCoordinator(
    private val schedule: (Long, () -> Unit) -> (() -> Unit),
    private val sessionReady: () -> Boolean,
    private val start: (SubscriptionRequest) -> Unit,
    private val invalid: (Long) -> Unit,
) {
    private data class Timer(val request: SubscriptionRequest, val validation: Boolean, var cancel: () -> Unit = {})

    @Volatile private var revisionValue = 0L
    private var closed = false
    private var timer: Timer? = null
    private var queued: SubscriptionRequest? = null
    private var active: SubscriptionRequest? = null
    private var acceptedSource: String? = null
    private var snapshotPending = false

    val revision: Long get() = revisionValue
    val inFlight: Boolean get() = active != null
    val hasWork: Boolean get() = timer?.validation == false || queued != null || active != null

    fun change(
        source: String,
        trigger: LoadTrigger,
        valid: Boolean,
        alreadyAccepted: Boolean = false,
    ): Long {
        if (closed) return revisionValue
        revisionValue++
        timer?.cancel?.invoke()
        timer = null
        queued = null
        val validation = !valid && source.isNotBlank() && trigger == LoadTrigger.TYPED
        if (validation || valid && !alreadyAccepted) {
            val request = SubscriptionRequest(source, revisionValue)
            val nextTimer = Timer(request, validation)
            timer = nextTimer
            nextTimer.cancel = schedule(trigger.delayMillis) { timerElapsed(nextTimer) }
        }
        return revisionValue
    }

    fun hasOutstanding(source: String): Boolean =
        timer?.let { !it.validation && it.request.source == source } == true || queued?.source == source || active?.source == source

    /** A current successful configure can be newer than the next backend snapshot. */
    fun isAlreadyAccepted(source: String, snapshotConfigured: Boolean, snapshotSource: String): Boolean =
        acceptedSource == source || (!snapshotPending && snapshotConfigured && snapshotSource == source)

    /** Clear accepted-source and pending-configure state after a fresh backend snapshot. */
    fun snapshotObserved() {
        acceptedSource = null
        snapshotPending = false
    }

    /** Start a request left queued while the backend session was unavailable. */
    fun sessionBecameReady() = startQueued()

    fun close() {
        closed = true
        active = null
        timer?.cancel?.invoke()
        timer = null
        queued = null
    }

    private fun timerElapsed(expected: Timer) {
        if (closed || timer !== expected) return
        timer = null
        if (expected.request.revision != revisionValue) return
        if (expected.validation) {
            invalid(expected.request.revision)
        } else {
            queued = expected.request
            startQueued()
        }
    }

    private fun startQueued() {
        if (closed || active != null || !sessionReady()) return
        val next = queued ?: return
        queued = null
        active = next
        // A later configure may replace the source represented by any earlier
        // accepted-source bridge before the next snapshot is observed.
        acceptedSource = null
        start(next)
    }

    fun complete(
        request: SubscriptionRequest,
        succeeded: Boolean = false,
        completed: (current: Boolean) -> Unit,
    ) {
        if (closed) return
        check(active == request) { "Completed request does not own the active subscription load" }
        active = null
        val current = request.revision == revisionValue
        snapshotPending = true
        if (current && succeeded) acceptedSource = request.source
        completed(current)
        startQueued()
    }
}
