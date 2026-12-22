package com.dobby.nativebridge

import android.app.PendingIntent
import android.content.ComponentName
import android.content.Context
import android.content.Intent
import android.graphics.drawable.Icon
import android.net.VpnService
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.service.quicksettings.Tile
import android.service.quicksettings.TileService
import com.dobby.presentation.AppInUse
import com.dobby.presentation.QuickTile
import com.dobby.presentation.TileAction
import com.dobby.presentation.TileLook
import com.dobby.presentation.TileSession
import com.dobby.ui.MainActivity
import com.dobby.ui.decodeSessionSnapshot
import com.dobby.vpn.R
import java.util.concurrent.LinkedBlockingQueue
import java.util.concurrent.ThreadPoolExecutor
import java.util.concurrent.TimeUnit
import org.json.JSONObject

/**
 * The Quick Settings tile: the VPN state in the shade, and Start or Stop one tap away.
 * Like the notification's Disconnect and Retry, it acts on the Go session without the Activity.
 * It is bound only while the shade shows it and holds nothing after that.
 */
open class DobbyTileService : TileService() {
    private val main = Handler(Looper.getMainLooper())

    override fun onStartListening() {
        listening = this
        refresh()
    }

    override fun onStopListening() {
        if (listening === this) listening = null
    }

    override fun onDestroy() {
        if (listening === this) listening = null
        super.onDestroy()
    }

    override fun onClick() {
        if (isLocked) unlockAndRun { tap() } else tap()
    }

    private fun refresh() {
        worker.execute {
            val look = runCatching { QuickTile.look(snapshot()) }.getOrDefault(TileLook.OFF)
            main.post { render(look) }
        }
    }

    private fun render(look: TileLook) {
        val tile = qsTile ?: return
        tile.state = if (look == TileLook.CONNECTED) Tile.STATE_ACTIVE else Tile.STATE_INACTIVE
        tile.label = getString(
            if (Build.VERSION.SDK_INT < Build.VERSION_CODES.Q && look == TileLook.CONNECTING) {
                R.string.vpn_notification_connecting
            } else {
                R.string.app_name
            },
        )
        tile.icon = Icon.createWithResource(this, R.drawable.ic_notification_sock)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.Q) {
            tile.subtitle = getString(when (look) {
                TileLook.CONNECTED -> R.string.vpn_notification_connected
                TileLook.CONNECTING -> R.string.vpn_notification_connecting
                TileLook.STOPPING -> R.string.vpn_notification_disconnecting
                TileLook.OFF -> R.string.vpn_notification_no_connection
            })
        }
        tile.updateTile()
    }

    /**
     * Attaches the core the way the VPN service does when the process was started for the tile alone.
     * The core then knows only the saved subscription URL, not an accepted subscription, so the session
     * is not configured and the tile opens the app, which loads it.
     */
    private fun snapshot(): TileSession {
        if (!NativeGoSession.isAvailable()) NativeGoSession.attach(this)
        val envelope = NativeGoSession.snapshot("")
        val session = decodeSessionSnapshot(JSONObject(envelope), envelope)
        return TileSession(
            session.sessionId, session.sequence, session.generation, session.digest, session.state, session.primaryAction,
            session.vpnActive, session.configured, session.canSwitch, session.recovering,
            activationId = session.activationId, serviceRestorePending = session.serviceRestorePending,
        )
    }

    internal fun tap() {
        worker.execute {
            val outcome = runCatching {
                val session = snapshot()
                val action = QuickTile.tap(session, backendAvailable = true, appInUse = AppInUse.now()) {
                    VpnService.prepare(this) != null
                }
                NativeVpnBridge.recordServiceDiagnostic(this, "tile.tap",
                    "action=$action state=${session.state} configured=${session.configured}")
                when (action) {
                    // A refused Stop (the session changed meanwhile) needs nothing more: the tile redraws the state below.
                    TileAction.STOP -> {
                        val activation = session.activationId?.takeIf { it > 0uL }?.toString()
                        val reply = NativeVpnBridge.stopSelection(applicationContext, session.sessionId, session.generation, activation)
                        refused(reply)?.let { NativeVpnBridge.recordServiceDiagnostic(this, "tile.stop_refused", it) }
                    }
                    TileAction.OPEN_APP -> main.post { openApp() }
                    TileAction.START -> start()
                }
            }
            outcome.exceptionOrNull()?.let {
                NativeVpnBridge.recordServiceDiagnostic(this, "tile.tap_failed", "Quick Settings tile tap failed", it)
                main.post { openApp() }
            }
            refresh()
        }
    }

    /**
     * The main button's start: prepare the VPN service, then send Start built from a snapshot read
     * right before it, so a session or subscription that changed meanwhile is rejected by the core.
     * The app-in-use check comes after that snapshot, as the last step before Start. It takes the app's
     * short lock only to read a consistent state; no core call runs under it. If the app becomes busy
     * after the check, the core's sequence and digest checks decide, as between the main button and
     * the tile. If the app is in use or the core refuses the Start, the tile opens the app.
     */
    private fun start() {
        lateinit var preparation: NativeVpnBridge.Preparation
        preparation = NativeVpnBridge.prepareForSelection(applicationContext, "source=quick_tile") { result ->
            if (result != NativeVpnBridge.PreparationResult.Ready) { openApp(); return@prepareForSelection }
            val submitted = Runnable {
                val outcome = runCatching {
                    val fresh = snapshot()
                    val request = QuickTile.startFrom(fresh, AppInUse.now())
                    if (request == null) "the app is in use or the session cannot start now"
                    else refused(NativeVpnBridge.startSelection(
                        request.sessionId, request.expectedSequence, request.mode, request.index,
                        request.digest, request.replaceCurrent, preparation,
                    ))
                }
                preparation.releaseStart()
                val reason = outcome.exceptionOrNull()?.toString() ?: outcome.getOrNull()
                if (reason != null) {
                    NativeVpnBridge.recordServiceDiagnostic(this, "tile.start_refused", reason)
                    main.post { openApp() }
                }
                refresh()
            }
            try {
                worker.execute(submitted)
            } catch (rejected: java.util.concurrent.RejectedExecutionException) {
                preparation.releaseStart()
                throw rejected
            }
        }
    }

    /** Null if the core accepted the command, else its refusal, e.g. CONFLICT or NOT_CONFIGURED. */
    private fun refused(envelope: String): String? =
        JSONObject(envelope).takeUnless { it.optBoolean("ok") }?.let { it.optJSONObject("error")?.toString() ?: envelope }

    internal open fun openApp() {
        val intent = Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startActivityAndCollapse(PendingIntent.getActivity(this, 0, intent, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT))
        } else {
            // Below Android 14 the PendingIntent overload does not exist; the Intent one is the only way there.
            @Suppress("DEPRECATION", "StartActivityAndCollapseDeprecated")
            startActivityAndCollapse(intent)
        }
    }

    companion object {
        @Volatile private var listening: DobbyTileService? = null

        // One short-lived thread: it ends when idle, so the tile keeps nothing running.
        private val worker = ThreadPoolExecutor(1, 1, 5, TimeUnit.SECONDS, LinkedBlockingQueue()).apply {
            allowCoreThreadTimeOut(true)
        }

        /** The VPN service calls this when the session state changes: a shown tile redraws, a hidden one is asked to listen. */
        internal fun stateChanged(context: Context) {
            val shown = listening
            if (shown != null) shown.refresh()
            else runCatching { requestListeningState(context, ComponentName(context, DobbyTileService::class.java)) }
        }
    }
}
