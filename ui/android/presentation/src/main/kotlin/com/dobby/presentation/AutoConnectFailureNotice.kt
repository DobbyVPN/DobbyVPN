package com.dobby.presentation

/** A user activation outlives candidate generations and background retries. */
data class AutoConnectFailureNotice(
    val sessionId: String = "",
    val activationId: ULong = 0uL,
    val phase: Phase = Phase.FINISHED,
    val retryDigest: String? = null,
    val failureDigest: String? = null,
) {
    enum class Phase { WAITING, OPEN, FINISHED }

    val open: Boolean get() = phase == Phase.OPEN

    fun admit(owner: String, activation: ULong, retryDigest: String? = null): AutoConnectFailureNotice {
        if (owner.isEmpty() || activation == 0uL || (owner == sessionId && activation <= activationId)) return this
        return AutoConnectFailureNotice(owner, activation, Phase.WAITING, retryDigest)
    }

    fun observe(owner: String, activation: ULong?, exhaustedDigest: String?, ended: Boolean): AutoConnectFailureNotice {
        if (ended) return end(owner, activation)
        if (!belongsTo(owner, activation)) return this
        return if (exhaustedDigest != null && phase == Phase.WAITING) {
            copy(phase = Phase.OPEN, failureDigest = exhaustedDigest)
        } else this
    }

    fun matches(owner: String, activation: ULong?): Boolean = open && belongsTo(owner, activation)

    fun finish(owner: String, activation: ULong?): AutoConnectFailureNotice =
        if (belongsTo(owner, activation) && phase != Phase.FINISHED) {
            copy(phase = Phase.FINISHED, retryDigest = null, failureDigest = null)
        } else this

    /** A terminal snapshot or accepted Stop can arrive before the Start reply. */
    fun end(owner: String, activation: ULong?): AutoConnectFailureNotice {
        if (owner.isEmpty() || activation == null || activation == 0uL) return this
        if (belongsTo(owner, activation)) return finish(owner, activation)
        return if (sessionId.isEmpty() || (sessionId == owner && activation > activationId)) {
            AutoConnectFailureNotice(owner, activation, Phase.FINISHED)
        } else this
    }

    private fun belongsTo(owner: String, activation: ULong?): Boolean =
        sessionId.isNotEmpty() && sessionId == owner && activationId == activation
}
