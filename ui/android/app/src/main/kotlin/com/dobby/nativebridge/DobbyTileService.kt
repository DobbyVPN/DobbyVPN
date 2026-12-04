package com.dobby.nativebridge

import android.app.PendingIntent
import android.content.ComponentName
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
            val look = runCatching { snapshot().let { QuickTile.look(it.state, it.recovering) } }.getOrDefault(TileLook.OFF)
            main.post { render(look) }
        }
    }

    private fun render(look: TileLook) {
        val tile = qsTile ?: return
        tile.state = if (look == TileLook.CONNECTED) Tile.STATE_ACTIVE else Tile.STATE_INACTIVE
        tile.label = getString(R.string.app_name)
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

    private fun snapshot(): TileSession {
        check(NativeGoSession.isAvailable()) { "Go backend is unavailable" }
        val envelope = NativeGoSession.snapshot("")
        val session = decodeSessionSnapshot(JSONObject(envelope), envelope)
        return TileSession(
            session.sessionId, session.sequence, session.generation, session.digest, session.state, session.primaryAction,
            session.vpnActive, session.configured, session.canSwitch, session.recovering,
        )
    }

    /** Reads whether the app is in use on the caller's thread: the main thread when the system calls onClick. */
    internal fun tap() {
        val appInUse = AppInUse.now()
        worker.execute {
            val outcome = runCatching {
                val session = snapshot()
                val action = QuickTile.tap(session, backendAvailable = true, appInUse = appInUse) {
                    VpnService.prepare(this) != null
                }
                NativeVpnBridge.recordServiceDiagnostic(this, "tile.tap",
                    "action=$action state=${session.state} configured=${session.configured} app_in_use=$appInUse")
                when (action) {
                    TileAction.STOP -> NativeGoSession.stop(session.sessionId, session.generation)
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
     */
    private fun start() {
        NativeVpnBridge.prepareForSelection(applicationContext, "source=quick_tile") { result ->
            if (result != NativeVpnBridge.PreparationResult.Ready) { openApp(); return@prepareForSelection }
            // The callback runs on the main thread, where the app keeps the state this reads.
            val appInUse = AppInUse.now()
            worker.execute {
                val outcome = runCatching {
                    val request = QuickTile.startFrom(snapshot(), appInUse)
                    when {
                        request != null -> NativeGoSession.startSelection(
                            request.sessionId, request.expectedSequence, request.mode, request.index,
                            request.digest, request.replaceCurrent,
                        )
                        appInUse -> main.post { openApp() }
                        else -> Unit // Something else started or stopped the session meanwhile.
                    }
                }
                outcome.exceptionOrNull()?.let {
                    NativeVpnBridge.recordServiceDiagnostic(this, "tile.start_failed", "Quick Settings tile start failed", it)
                    main.post { openApp() }
                }
                refresh()
            }
        }
    }

    internal open fun openApp() {
        val intent = Intent(this, MainActivity::class.java).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startActivityAndCollapse(PendingIntent.getActivity(this, 0, intent, PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT))
        } else {
            @Suppress("DEPRECATION")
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
        internal fun stateChanged(service: DobbyVpnService) {
            val shown = listening
            if (shown != null) shown.refresh()
            else runCatching { requestListeningState(service, ComponentName(service, DobbyTileService::class.java)) }
        }
    }
}
