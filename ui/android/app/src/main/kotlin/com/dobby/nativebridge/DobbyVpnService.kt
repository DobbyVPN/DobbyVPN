package com.dobby.nativebridge

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Intent
import android.net.VpnService
import android.os.ParcelFileDescriptor
import android.util.Log
import com.dobby.presentation.PartialTunnelCleanup
import com.dobby.vpn.R
import com.dobby.ui.decodeSessionSnapshot
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import org.json.JSONArray
import org.json.JSONObject

/** Android-only VPN boundary for the Go-owned session manager. */
class DobbyVpnService : VpnService() {
    companion object {
        const val ACTION_PREPARE = "com.dobby.vpn.action.PREPARE"
        private const val ACTION_RETRY = "com.dobby.vpn.action.RETRY"
        private const val ACTION_DISCONNECT = "com.dobby.vpn.action.DISCONNECT"
        private const val CHANNEL = "dobby_vpn"
        private const val NOTIFICATION_ID = 101
        private const val RESTORE_FAILURE_NOTIFICATION_ID = 102
        private const val TAG = "DobbyVpnService"
    }

    @Volatile private var retiring = false
    @Volatile private var shuttingDown = false
    private var rejectedOwner = false
    @Volatile private var attached = false
    @Volatile private var foregroundReady = false
    private var goStopConfirmed = false
    @Volatile private var restorationRunning = false
    private var restoreNoticeSerial = 0L
    private var operationFailure: Throwable? = null
    // The notification follows Go's state changes. Snapshot reads and the
    // notification actions run here, off the service lock and Go's callback.
    private val notifier = Executors.newSingleThreadScheduledExecutor()
    private var notificationPending = false
    @Volatile private var shownState = "CONNECTING"
    @Volatile private var shownRetryAt = 0L
    @Volatile private var shownCanRetry = false

    private fun recordFailure(event: String, failure: Throwable) {
        operationFailure = failure
        if (NativeGoSession.isLoggerReady()) NativeVpnBridge.recordServiceDiagnostic(this, event, "Android native bridge operation failed", failure)
        else NativeVpnBridge.recordNativeFailure(this, event, failure)
    }

    private var activeSession: String? = null
    private var activeGeneration: Long = -1
    private var vpnInterface: ParcelFileDescriptor? = null
    private var underlyingNetwork: UnderlyingNetworkOwner? = null
    private var cleanup: PartialTunnelCleanup? = null
    private var goTunFd: Int = -1
    private var lastClosedSession: String? = null
    private var lastClosedGeneration: Long = -1
    private var lastClosedFd: Int = -1
    private var lastCloseSucceeded: Boolean? = null

    override fun onCreate() {
        super.onCreate()
        if (!NativeVpnBridge.serviceCreated(this)) {
            rejectedOwner = true
            stopSelf()
            return
        }
        try {
            NativeGoSession.attach(this)
            NativeVpnBridge.attach(this)
            attached = true
        } catch (failure: Throwable) {
            retiring = true
            recordFailure("vpn.service.attach_failed", failure)
            NativeVpnBridge.serviceFailed(this, failure)
            stopSelf()
            return
        }
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.attached", "service=${System.identityHashCode(this)}")
        Log.i(TAG, "VPN service created")
    }

    @Synchronized
    internal fun isReadyForTunnel(): Boolean = attached && foregroundReady && !retiring && !shuttingDown

    internal fun isRetiring(): Boolean = retiring

    @Synchronized
    internal fun dismissRestoreFailure() {
        restoreNoticeSerial++
        getSystemService(NotificationManager::class.java).cancel(RESTORE_FAILURE_NOTIFICATION_ID)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_PREPARE || intent?.action == ACTION_RETRY || intent?.action == ACTION_DISCONNECT) {
            dismissRestoreFailure()
        }
        try {
            ensureForeground()
            foregroundReady = true
            NativeVpnBridge.serviceReady(this)
        } catch (failure: Throwable) {
            retiring = true
            recordFailure("vpn.service.foreground_failed", failure)
            NativeVpnBridge.serviceFailed(this, failure)
            stopSelf(startId)
            return START_NOT_STICKY
        }
        if (!isReadyForTunnel()) {
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf(startId)
            return START_NOT_STICKY
        }
        if (intent?.action == ACTION_RETRY || intent?.action == ACTION_DISCONNECT) {
            val action = intent.action
            onNotifier { runNotificationAction(action == ACTION_RETRY) }
            return START_STICKY
        }
        // PREPARE belongs to an app command; Go already has that selection.
        // Android's always-on start has the VpnService action. A null intent
        // restores a killed sticky service only if the user had left it on.
        if (intent == null || intent.action == VpnService.SERVICE_INTERFACE) {
            val serial = synchronized(this) {
                if (restorationRunning || retiring || shuttingDown) null else {
                    restorationRunning = true
                    dismissRestoreFailure()
                    restoreNoticeSerial
                }
            }
            if (serial != null) {
                val onlyPreviouslyEnabled = intent == null
                Thread({
                    try {
                        // Restore invokes JNI callbacks that take this service's monitor.
                        // Never hold it while calling Go.
                        val reply = JSONObject(NativeGoSession.restore(onlyPreviouslyEnabled))
                        if (reply.optBoolean("ok")) {
                            NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.restored", reply.toString())
                            if (reply.getJSONObject("result").optLong("generation") == 0L) {
                                synchronized(this) {
                                    if (serial == restoreNoticeSerial && !retiring && !shuttingDown) {
                                        if (vpnInterface == null && underlyingNetwork == null) {
                                            stopForeground(STOP_FOREGROUND_REMOVE)
                                            foregroundReady = false
                                            stopSelf(startId)
                                        }
                                        restoreNoticeSerial++
                                    }
                                }
                            }
                        } else {
                            NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.restore_failed", reply.toString(), level = "ERROR")
                            val error = reply.getJSONObject("error")
                            finishRestoreFailure(serial, startId, error.getString("code"), error.getString("message"))
                        }
                    } catch (failure: Throwable) {
                        recordFailure("vpn.service.restore_failed", failure)
                        finishRestoreFailure(serial, startId, "INTERNAL", failure.message.orEmpty())
                    } finally {
                        synchronized(this) { restorationRunning = false }
                    }
                }, "dobby-vpn-restore").start()
            }
        }
        return START_STICKY
    }

    private fun finishRestoreFailure(serial: Long, startId: Int, failureCode: String, failureMessage: String) {
        synchronized(this) {
            if (serial != restoreNoticeSerial || retiring || shuttingDown) return
            val benign = failureCode == "CANCELED" || failureCode == "STALE_GENERATION" ||
                (failureCode == "CONFLICT" && failureMessage == "automatic startup was superseded")
            if (!benign) {
                if (vpnInterface != null) {
                    redrawNotification()
                } else {
                    getSystemService(NotificationManager::class.java).notify(
                        RESTORE_FAILURE_NOTIFICATION_ID, buildRestoreFailureNotification(failureCode),
                    )
                }
            }
            // Partial native cleanup must retain its owner and foreground service.
            if (vpnInterface == null && underlyingNetwork == null) {
                stopForeground(STOP_FOREGROUND_REMOVE)
                foregroundReady = false
                stopSelf(startId)
            }
            // Consume this presentation only after its posting and cleanup decisions.
            restoreNoticeSerial++
        }
    }

    @Synchronized
    fun acquireTunnel(sessionID: String, generation: Long, dnsServersJSON: String): String {
        operationFailure = null
        val fd = if (isReadyForTunnel()) acquireDescriptor(sessionID, generation, dnsServersJSON) else -1
        return JSONObject().put("fd", fd).put("cleanup_pending", vpnInterface != null || underlyingNetwork != null)
            .apply {
                if (fd < 0) {
                    if (operationFailure is NoPhysicalNetworkException) {
                        put("error_code", "NO_NETWORK")
                        put("error", "No physical network is available")
                    } else {
                        put("error", operationFailure?.stackTraceToString() ?: "VPN service is stopping")
                    }
                }
            }
            .toString()
    }

    private fun acquireDescriptor(sessionID: String, generation: Long, dnsServersJSON: String): Int {
        if (activeSession != null && activeSession != sessionID) {
            recordFailure(
                "vpn.service.acquire_rejected",
                IllegalStateException("VPN tunnel is owned by a different session"),
            )
            return -1
        }
        if (activeGeneration > generation || vpnInterface != null || underlyingNetwork != null) {
            recordFailure(
                "vpn.service.acquire_rejected",
                IllegalStateException("VPN tunnel is already active or generation is stale"),
            )
            return -1
        }
        goStopConfirmed = false
        try {
            ensureForeground()
        } catch (failure: Throwable) {
            recordFailure("vpn.service.foreground_failed", failure)
            return -1
        }
        val established = try {
            val dnsServers = parseDnsServers(dnsServersJSON)
            activeSession = sessionID
            activeGeneration = generation
            cleanup = PartialTunnelCleanup(
                hasDescriptor = { vpnInterface != null },
                closeDescriptor = { vpnInterface?.close(); vpnInterface = null },
                hasNetwork = { underlyingNetwork != null },
                cancelDns = { underlyingNetwork?.cancelQueries() },
                stopNetwork = { underlyingNetwork?.stop(); underlyingNetwork = null },
            )
            val owner = UnderlyingNetworkOwner(this) { message, failure ->
                NativeVpnBridge.recordServiceDiagnostic(
                    this, "vpn.underlying_network", message, failure = failure)
            }
            underlyingNetwork = owner
            val physical = owner.start()
            val builder = Builder()
                .setSession("Dobby VPN")
                .setMtu(1280) // IPv6 minimum; matches the shared packet stack.
                .addAddress("10.7.0.2", 32)
                .addAddress("fd00:dbb::2", 128)
                .setUnderlyingNetworks(arrayOf(physical))
                .addRoute("0.0.0.0", 0)
                .addRoute("::", 0)
            dnsServers.forEach { builder.addDnsServer(it) }
            builder.establish()
        } catch (failure: Throwable) {
            Log.e(TAG, "VPN interface establish failed", failure)
            recordFailure("vpn.service.establish_failed", failure)
            return -1
        } ?: run {
            recordFailure(
                "vpn.service.establish_failed",
                IllegalStateException("VpnService.Builder.establish returned null"),
            )
            return -1
        }

        activeSession = sessionID
        activeGeneration = generation
        vpnInterface = established
        goTunFd = -1
        try {
            checkNotNull(underlyingNetwork) { "Underlying network owner is unavailable" }.established()
        } catch (failure: Throwable) {
            recordFailure("vpn.service.underlying_bind_failed", failure)
            return -1
        }
        val duplicate = try {
            ParcelFileDescriptor.dup(established.fileDescriptor)
        } catch (failure: Throwable) {
            Log.e(TAG, "VPN interface duplication failed", failure)
            recordFailure("vpn.service.duplicate_failed", failure)
            return -1
        }
        val detached = try {
            duplicate.detachFd()
        } catch (failure: Throwable) {
            try { duplicate.close() } catch (cleanupFailure: Throwable) {
                failure.addSuppressed(cleanupFailure)
            }
            Log.e(TAG, "VPN descriptor transfer failed", failure)
            recordFailure("vpn.service.detach_failed", failure)
            return -1
        }
        activeSession = sessionID
        activeGeneration = generation
        vpnInterface = established
        goTunFd = detached
        lastClosedSession = null
        lastClosedGeneration = -1
        lastClosedFd = -1
        lastCloseSucceeded = null
        return detached
    }

    private fun parseDnsServers(dnsServersJSON: String): List<String> {
        val servers = JSONArray(dnsServersJSON)
        if (servers.length() == 0) throw IllegalArgumentException("VPN DNS server list is empty")
        return (0 until servers.length()).map { index ->
            val server = servers.get(index) as? String
                ?: throw IllegalArgumentException("VPN DNS server at index $index is not a string")
            if (server.isBlank()) throw IllegalArgumentException("VPN DNS server at index $index is empty")
            server
        }
    }

    @Synchronized
    fun releaseTunnel(sessionID: String, generation: Long, fd: Int, timeoutMillis: Long): String {
        operationFailure = null
        val released = timeoutMillis > 0 && releaseDescriptor(sessionID, generation, fd)
        return JSONObject().put("cleanup_pending", !released)
            .apply { if (!released) put("error", operationFailure?.stackTraceToString() ?: "VPN release remains pending") }
            .toString()
    }

    private fun releaseDescriptor(sessionID: String, generation: Long, fd: Int): Boolean {
        if (sessionID == lastClosedSession && generation == lastClosedGeneration && fd == lastClosedFd) {
            return lastCloseSucceeded ?: false
        }
        if (sessionID != activeSession || generation != activeGeneration || fd != goTunFd) {
            recordFailure(
                "vpn.service.release_rejected",
                IllegalStateException("VPN release did not match the active session, generation, and descriptor"),
            )
            return false
        }
        return closeTunnel()
    }

    @Synchronized
    fun protectProtocolSocket(sessionID: String, generation: Long, fd: Int): Boolean {
        if (sessionID != activeSession || generation != activeGeneration || fd < 0 || vpnInterface == null) {
            recordFailure(
                "vpn.service.protect_rejected",
                IllegalStateException("VPN socket protect request did not match the active session, generation, and descriptor"),
            )
            return false
        }
        return try {
            checkNotNull(underlyingNetwork) { "Underlying network owner is unavailable" }.protect(fd)
        } catch (failure: Throwable) {
            recordFailure("vpn.service.protect_failed", failure)
            throw failure
        }
    }

    private fun networkOwner(sessionID: String, generation: Long): UnderlyingNetworkOwner = synchronized(this) {
        check(sessionID == activeSession && generation == activeGeneration && !shuttingDown) {
            "Underlying network request does not match the active owner"
        }
        checkNotNull(underlyingNetwork) { "Underlying network owner is unavailable" }
    }

    private fun dnsReply(operation: () -> String): String = try { operation() } catch (failure: Throwable) {
        NativeVpnBridge.recordNativeFailure(this, "vpn.underlying_dns_failed", failure)
        JSONObject().put("error", failure.stackTraceToString()).toString()
    }

    fun underlyingNetwork(sessionID: String, generation: Long): String = dnsReply {
        networkOwner(sessionID, generation).snapshot()
    }

    fun resolveUnderlying(sessionID: String, generation: Long, revision: String, queryID: Long, host: String, timeoutMillis: Long): String = dnsReply {
        networkOwner(sessionID, generation).resolve(revision, queryID, host, timeoutMillis)
    }

    fun cancelUnderlying(queryID: Long) { synchronized(this) { underlyingNetwork }?.cancel(queryID) }
    fun finishUnderlying(queryID: Long) { synchronized(this) { underlyingNetwork }?.finish(queryID) }

    @Synchronized
    fun publishState(sessionID: String, generation: Long, state: String, failureCode: String) {
        val active = sessionID == activeSession && generation == activeGeneration
        val released = sessionID == lastClosedSession && generation == lastClosedGeneration && lastCloseSucceeded == true
        if ((!active && !released) || (vpnInterface != null && !active)) return
        if (!retiring && !shuttingDown && (active || (released && activeSession == null)) &&
            (state == "CONNECTED" || state == "IDLE")) {
            dismissRestoreFailure()
        }
        DobbyTileService.stateChanged(this)
        val message = "Go state=$state generation=$generation failure=$failureCode"
        Log.i(TAG, message)
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.state", message)
        if (vpnInterface != null) {
            redrawNotification()
        } else if (state == "IDLE" || state == "FAILED") {
            goStopConfirmed = released && underlyingNetwork == null
            // Explicit Stop releases the network, not this reusable Android
            // service instance. Queuing stopSelf here races an immediate Start
            // and can destroy the service after it accepts the new network.
            // Android still owns termination of the now-background service.
            stopForeground(STOP_FOREGROUND_REMOVE)
            foregroundReady = false
        }
    }

    override fun onRevoke() {
        shutdownOwner()
        super.onRevoke()
    }

    override fun onDestroy() {
        shutdownOwner()
        notifier.shutdown()
        super.onDestroy()
    }

    private fun shutdownOwner() {
        val alreadyReleased = synchronized(this) {
            if (rejectedOwner || !attached || shuttingDown) return
            retiring = true
            shuttingDown = true
            // Invalidate work still running, but leave an already posted terminal
            // notification visible after this service is destroyed.
            restoreNoticeSerial++
            goStopConfirmed && vpnInterface == null && underlyingNetwork == null
        }
        val owner = "service=${System.identityHashCode(this)}"
        if (alreadyReleased) {
            // Go published its terminal state after releasing this network.
            // Retire synchronously before Android can create another service;
            // a delayed global Stop would otherwise stop that replacement.
            NativeVpnBridge.detach(this)
            NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.detached", "$owner mode=confirmed_stop")
            return
        }
        // OS callbacks run on the main thread. Keep this service reachable by
        // Go's release callback until the one owner confirms cleanup.
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.shutdown", "$owner mode=stop_and_wait")
        Thread({
            val failure = try {
                NativeGoSession.stopAndWait()
            } catch (error: Throwable) {
                recordFailure("vpn.service.shutdown_failed", error)
                return@Thread
            }
            if (failure.isEmpty()) {
                stopForeground(STOP_FOREGROUND_REMOVE)
                NativeVpnBridge.detach(this)
                NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.detached", "$owner mode=stop_and_wait")
            } else {
                recordFailure("vpn.service.shutdown_failed", IllegalStateException(failure))
            }
        }, "dobby-vpn-shutdown").start()
    }

    private fun closeTunnel(): Boolean {
        if (activeSession == null && vpnInterface == null && underlyingNetwork == null) return lastCloseSucceeded ?: true
        val closingSession = activeSession
        val closingGeneration = activeGeneration
        val closingFd = goTunFd
        val phases = cleanup
        if (phases == null && (vpnInterface != null || underlyingNetwork != null)) {
            recordFailure("vpn.service.close_failed", IllegalStateException("VPN cleanup owner is missing"))
            return false
        }
        val failure = phases?.release()
        if (failure != null) {
            Log.e(TAG, "VPN close failed", failure)
            recordFailure("vpn.service.close_failed", failure)
            return false
        }
        cleanup = null
        goTunFd = -1
        activeGeneration = -1
        activeSession = null
        lastClosedSession = closingSession
        lastClosedGeneration = closingGeneration
        lastClosedFd = closingFd
        lastCloseSucceeded = true
        return true
    }

    private fun ensureForeground() {
        val manager = getSystemService(NotificationManager::class.java)
        manager.createNotificationChannel(NotificationChannel(CHANNEL, "Dobby VPN", NotificationManager.IMPORTANCE_LOW))
        startForeground(NOTIFICATION_ID, buildNotification())
    }

    // Go may still publish after onDestroy until it releases the network; the
    // notification is gone by then, so a closed executor just drops the task.
    private fun onNotifier(task: () -> Unit) {
        try {
            notifier.execute(task)
        } catch (_: java.util.concurrent.RejectedExecutionException) {
        }
    }

    @Synchronized
    internal fun redrawNotification() {
        if (vpnInterface == null || retiring || notificationPending) return
        // Android can discard frequent updates to one notification. Read the latest
        // snapshot once per burst so the final protected failure reaches the drawer.
        notificationPending = true
        notifier.schedule({
            try {
                refreshNotification()
            } catch (failure: Exception) {
                recordFailure("vpn.service.notification_failed", failure)
            }
        }, 1, TimeUnit.SECONDS)
    }

    // Reads the state Go has just published, with the time of a scheduled
    // automatic retry, and redraws the notification once per state change.
    private fun refreshNotification() {
        synchronized(this) {
            notificationPending = false
            if (vpnInterface == null || retiring) return
        }
        val envelope = NativeGoSession.snapshot("")
        val snapshot = JSONObject(envelope)
        val session = decodeSessionSnapshot(snapshot, envelope)
        val retryAt = snapshot.getJSONObject("result").optLong("next_retry_at_unix_ms")
        synchronized(this) {
            if (vpnInterface == null || retiring) return
            shownState = session.state
            shownCanRetry = session.protectedFailure
            shownRetryAt = retryAt
            getSystemService(NotificationManager::class.java).notify(NOTIFICATION_ID, buildNotification())
        }
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.notification_updated",
            "state=${session.state} generation=${session.generation} retry=${session.protectedFailure} next_retry_at_unix_ms=$retryAt")
    }

    // Retry repeats the failed selection, as the app's Retry does; Disconnect
    // stops the session. Both act on the current snapshot.
    private fun runNotificationAction(retry: Boolean) {
        val outcome = runCatching {
            val envelope = NativeGoSession.snapshot("")
            val session = decodeSessionSnapshot(JSONObject(envelope), envelope)
            when {
                retry && session.protectedFailure && prepare(this) == null -> NativeGoSession.startSelection(
                    session.sessionId, session.sequence, session.activeMode, session.activeIndex, session.activeDigest, false,
                )
                retry -> "retry skipped: state=${session.state} can_retry=${session.protectedFailure}"
                else -> NativeGoSession.stop(session.sessionId, session.generation, session.activationId?.takeIf { it > 0uL }?.toString())
            }
        }
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.notification_action",
            "action=${if (retry) "retry" else "disconnect"} reply=${outcome.getOrNull()}", outcome.exceptionOrNull())
    }

    private fun buildRestoreFailureNotification(failureCode: String): Notification {
        val body = when (failureCode) {
            "MALFORMED_CONFIG" -> R.string.vpn_notification_restore_invalid
            "CONFLICT" -> R.string.vpn_notification_restore_selection_changed
            "NOT_CONFIGURED" -> R.string.vpn_notification_restore_not_configured
            else -> R.string.vpn_notification_restore_hint
        }
        val launcher = packageManager.getLaunchIntentForPackage(packageName)?.let {
            PendingIntent.getActivity(this, 0, it, PendingIntent.FLAG_IMMUTABLE)
        }
        return Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_notification_sock)
            .setContentTitle(getString(R.string.vpn_notification_restore_failed))
            .setContentText(getString(body))
            .setOngoing(false)
            .setAutoCancel(true)
            .setShowWhen(false)
            .setContentIntent(launcher)
            .addAction(Notification.Action.Builder(null, getString(R.string.vpn_notification_open_app), launcher).build())
            .build()
    }

    private fun buildNotification(): Notification {
        val state = if (vpnInterface == null) "CONNECTING" else shownState
        val retryAt = if (state == "FAILED") shownRetryAt else 0L
        val title = when (state) {
            "CONNECTED" -> getString(R.string.vpn_notification_connected)
            "FAILED" -> getString(R.string.vpn_notification_no_connection)
            "STOPPING" -> getString(R.string.vpn_notification_disconnecting)
            else -> getString(R.string.vpn_notification_connecting)
        }
        val builder = Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_notification_sock)
            .setContentTitle(title)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setContentIntent(packageManager.getLaunchIntentForPackage(packageName)?.let {
                PendingIntent.getActivity(this, 0, it, PendingIntent.FLAG_IMMUTABLE)
            })
        if (state == "FAILED") {
            builder.setContentText(getString(if (retryAt > 0) R.string.vpn_notification_retrying else R.string.vpn_notification_retry_hint))
        }
        // The system draws the countdown; nothing redraws the notification every second.
        if (retryAt > System.currentTimeMillis()) {
            builder.setWhen(retryAt).setShowWhen(true).setUsesChronometer(true).setChronometerCountDown(true)
        } else {
            builder.setShowWhen(false)
        }
        if (state == "FAILED" && shownCanRetry) builder.addAction(notificationAction(getString(R.string.vpn_notification_retry), ACTION_RETRY, 1))
        if (state != "STOPPING") builder.addAction(notificationAction(getString(R.string.vpn_notification_disconnect), ACTION_DISCONNECT, 2))
        return builder.build()
    }

    private fun notificationAction(title: String, action: String, requestCode: Int): Notification.Action {
        val intent = Intent(this, DobbyVpnService::class.java).setAction(action)
        val pending = PendingIntent.getService(this, requestCode, intent, PendingIntent.FLAG_IMMUTABLE)
        return Notification.Action.Builder(null, title, pending).build()
    }
}
