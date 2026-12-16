package com.dobby.presentation

/** What the Quick Settings tile shows. */
enum class TileLook { OFF, CONNECTING, CONNECTED, STOPPING }

/** What a tap on the tile does. */
enum class TileAction { START, STOP, OPEN_APP }

/** The session fields the tile reads from a snapshot. */
data class TileSession(
    val sessionId: String,
    val sequence: Long,
    val generation: Long,
    val digest: String,
    val state: String,
    val primaryAction: String,
    val vpnActive: Boolean,
    val configured: Boolean,
    val canSwitch: Boolean,
    val recovering: Boolean,
    val activationId: ULong? = null,
    val serviceRestorePending: Boolean = false,
)

/** The Start command the tile sends: the main button's Auto start. */
data class TileStart(
    val sessionId: String,
    val expectedSequence: Long,
    val mode: String,
    val index: Int,
    val digest: String,
    val replaceCurrent: Boolean,
)

/** The tile's decisions, taken from the same session fields the app's main button uses. */
object QuickTile {
    fun look(session: TileSession): TileLook = look(session.state, session.recovering, session.serviceRestorePending)

    fun look(state: String, recovering: Boolean, serviceRestorePending: Boolean = false): TileLook = when {
        recovering -> TileLook.CONNECTING
        state == "CONNECTED" -> TileLook.CONNECTED
        state == "PROBING" || state == "PREPARING" -> TileLook.CONNECTING
        state == "STOPPING" -> TileLook.STOPPING
        serviceRestorePending && (state == "IDLE" || state == "CONFIGURED") -> TileLook.CONNECTING
        else -> TileLook.OFF
    }

    /**
     * A running, connecting or protected session is stopped. A start needs an accepted subscription
     * and VPN consent, and is left to the app while its screen is open or busy (see [AppInUse]).
     */
    fun tap(session: TileSession, backendAvailable: Boolean, appInUse: Boolean, consentNeeded: () -> Boolean): TileAction = when {
        !backendAvailable -> TileAction.OPEN_APP
        session.primaryAction == "STOP" || session.vpnActive -> TileAction.STOP
        !session.configured || session.primaryAction != "START" && !session.canSwitch -> TileAction.OPEN_APP
        appInUse -> TileAction.OPEN_APP
        consentNeeded() -> TileAction.OPEN_APP
        else -> TileAction.START
    }

    /**
     * The Start built from a snapshot read just before sending it. Its sequence and digest are that
     * snapshot's, so the core rejects the start if the session or the accepted subscription changed
     * since (sequence and digest checks in core/sessionapi Start), exactly as for the main button.
     */
    fun startFrom(fresh: TileSession, appInUse: Boolean): TileStart? =
        if (tap(fresh, backendAvailable = true, appInUse = appInUse) { false } != TileAction.START) null
        else TileStart(fresh.sessionId, fresh.sequence, "AUTO_SELECT", 0, fresh.digest, replaceCurrent = true)
}

/**
 * Whether the app's screen is open, or the app is loading a subscription, holds an unapplied URL or a
 * load error, or waits for the VPN consent. Those states exist only in the app, so the tile leaves
 * starting to the app while this is true. The app's controller registers the check.
 *
 * The app changes these states under [claim], a short lock, and [now] reads them under it, so the
 * tile never sees a half-done change (a load that ended but whose error is not set yet). Nothing
 * calls the core under this lock: the main thread takes it. Between the tile's check and its Start
 * the core's sequence and digest checks decide, as they do between the main button and the tile.
 */
object AppInUse {
    private val gate = Any()
    @Volatile private var owner: Any? = null
    @Volatile private var check: (() -> Boolean)? = null

    fun <T> claim(change: () -> T): T = synchronized(gate) { change() }

    fun register(owner: Any, inUse: () -> Boolean) = claim {
        this.check = inUse
        this.owner = owner
    }

    fun unregister(owner: Any) = claim {
        if (this.owner === owner) {
            this.owner = null
            check = null
        }
    }

    fun now(): Boolean = synchronized(gate) { check?.invoke() == true }
}
