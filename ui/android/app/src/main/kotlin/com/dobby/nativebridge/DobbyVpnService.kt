package com.dobby.nativebridge

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Intent
import android.net.VpnService
import android.net.Uri
import android.os.ParcelFileDescriptor
import android.util.Log
import com.dobby.presentation.ForegroundOwnership
import com.dobby.presentation.PartialTunnelCleanup
import com.dobby.vpn.R
import com.dobby.ui.AutoConnectFailureStore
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
        internal const val ACTION_RESTORE_AFTER_UPDATE = "com.dobby.vpn.action.RESTORE_AFTER_UPDATE"
        internal const val EXTRA_RESTORE_GENERATION = "restore_generation"
        private const val EXTRA_NOTIFICATION_SESSION = "notification_session_id"
        private const val EXTRA_NOTIFICATION_GENERATION = "notification_generation"
        private const val EXTRA_NOTIFICATION_ACTIVATION = "notification_activation_id"
        private const val NOTIFICATION_ID = 101
        private const val TAG = "DobbyVpnService"
    }

    private data class NotificationOwner(val sessionId: String, val generation: Long, val activationId: String?)

    @Volatile private var retiring = false
    @Volatile private var shuttingDown = false
    private var rejectedOwner = false
    @Volatile private var attached = false
    @Volatile private var foregroundReady = false
    private var goStopConfirmed = false
    @Volatile private var restorationRunning = false
    private var restoreNoticeSerial = 0L
    private var latestStartId = 0
    private var prepareForegroundStartId: Int? = null
    private var retryForegroundStartId: Int? = null
    private val foregroundOwnership = ForegroundOwnership()
    private var runningPackageGeneration = 0L
    private var packageRestorePreviousNetworkGeneration = -1L
    private var queuedPackageGeneration = 0L
    private var operationFailure: Throwable? = null
    // The notification follows Go's state changes. Snapshot reads and the
    // notification actions run here, off the service lock and Go's callback.
    private val notifier = Executors.newSingleThreadScheduledExecutor()
    private var notificationPending = false
    @Volatile private var shownState = "CONNECTING"
    @Volatile private var shownRetryAt = 0L
    @Volatile private var shownCanRetry = false
    private var shownOwner: NotificationOwner? = null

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
    private var lastClosedForegroundConsumed = false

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

    @Synchronized
    internal fun beginRestoreNotice(packageUpdate: Boolean = false): Long {
        // A stale package token must not erase the warning from an earlier
        // attempt. CONNECTED or a user command dismisses it independently.
        if (packageUpdate) restoreNoticeSerial++ else dismissRestoreFailure()
        return restoreNoticeSerial
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        val action = intent?.action
        val disconnectOwner = if (action == ACTION_DISCONNECT && intent != null) notificationOwner(intent) else null
        val packageRestore = action == ACTION_RESTORE_AFTER_UPDATE
        val packageGeneration = if (packageRestore) intent?.getLongExtra(EXTRA_RESTORE_GENERATION, 0) ?: 0 else 0
        if (action == ACTION_PREPARE || action == ACTION_RETRY || action == ACTION_DISCONNECT) {
            synchronized(this) {
                if (action != ACTION_DISCONNECT || !restorationRunning) dismissRestoreFailure()
            }
        }
        // A null intent restarts the sticky service. SERVICE_INTERFACE is
        // Android's always-on start. PREPARE belongs to an app command.
        val restore = intent == null || action == SERVICE_INTERFACE || packageGeneration > 0
        val ready: Boolean
        val finishPrepare: ((Boolean) -> Unit)?
        val serial = try {
            val admitted = synchronized(this) {
                // Earlier Restore cleanup takes the same lock. It must see
                // the admitted request before it can remove its foreground.
                latestStartId = startId
                // PREPARE and Retry can share a foreground raised by either
                // command. Keep the Retry's cleanup until its outcome is known.
                if (action == ACTION_RETRY) {
                    retryForegroundStartId = startId.takeIf {
                        !foregroundReady || retryForegroundStartId != null || prepareForegroundStartId != null
                    }
                } else if (action != ACTION_PREPARE) {
                    prepareForegroundStartId = null
                    retryForegroundStartId = null
                }
                // Hold this command until the main-thread bridge has either
                // reserved Start for its waiter or discarded the canceled work.
                finishPrepare = if (action == ACTION_PREPARE) prepareCommandLocked(startId) else null
                ensureForeground()
                foregroundReady = true
                redrawNotification()
                ready = isReadyForTunnel()
                if (restore && ready) admitRestoreLocked(packageGeneration) else null
            }
            NativeVpnBridge.serviceReady(this, finishPrepare)
            admitted
        } catch (failure: Throwable) {
            retiring = true
            recordFailure("vpn.service.foreground_failed", failure)
            NativeVpnBridge.serviceFailed(this, failure)
            refusePackageRestore(packageGeneration)
            stopSelf(startId)
            return START_NOT_STICKY
        }
        // A queued Restore may already run or finish while serviceReady is
        // delivered. Base its admission on the ready state captured above.
        if (if (restore) !ready else !isReadyForTunnel()) {
            refusePackageRestore(packageGeneration)
            stopForeground(STOP_FOREGROUND_REMOVE)
            stopSelf(startId)
            return START_NOT_STICKY
        }
        if (action == ACTION_RETRY || action == ACTION_DISCONNECT) {
            onNotifier { runNotificationAction(action == ACTION_RETRY, disconnectOwner, startId) }
            return START_STICKY
        }
        if (serial != null) runRestore(intent == null, packageGeneration, serial)
        return START_STICKY
    }

    private fun admitRestoreLocked(packageGeneration: Long): Long? {
        if (!restorationRunning) return beginRestoreLocked(packageGeneration)
        // Go can reserve the update once the previous call returns,
        // while this service is still handling its result.
        if (packageGeneration > 0 && packageGeneration != runningPackageGeneration) {
            queuedPackageGeneration = packageGeneration
        }
        return null
    }

    private fun beginRestoreLocked(packageGeneration: Long): Long {
        restorationRunning = true
        goStopConfirmed = false
        foregroundOwnership.beginRestore()
        runningPackageGeneration = packageGeneration
        if (packageGeneration > 0) {
            // The package token is not a network generation. A late state from the
            // last released network must not retire this restore before it acquires.
            packageRestorePreviousNetworkGeneration = lastClosedGeneration
        }
        return beginRestoreNotice(packageGeneration > 0)
    }

    private fun runRestore(onlyPreviouslyEnabled: Boolean, packageGeneration: Long, serial: Long) {
        Thread({
            try {
                // Restore invokes JNI callbacks that take this service's monitor.
                // Never hold it while calling Go.
                val raw = if (packageGeneration > 0) {
                    NativeGoSession.restorePackageUpdate(packageGeneration, prepare(this) == null)
                } else {
                    NativeGoSession.restore(onlyPreviouslyEnabled)
                }
                val reply = JSONObject(raw)
                if (reply.optBoolean("ok")) {
                    NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.restored", reply.toString())
                    finishRestoreSuccess(serial, reply.getJSONObject("result").getLong("generation"))
                } else {
                    NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.restore_failed", reply.toString(), level = "ERROR")
                    val error = reply.getJSONObject("error")
                    finishRestoreFailure(serial, error.getString("code"), error.getString("message"))
                }
            } catch (failure: Throwable) {
                recordFailure("vpn.service.restore_failed", failure)
                finishRestoreFailure(serial, "INTERNAL", failure.message.orEmpty())
            } finally {
                finishRestoreWorker()
            }
        }, "dobby-vpn-restore").start()
    }

    private fun finishRestoreWorker() {
        val generation: Long
        val serial = synchronized(this) {
            generation = queuedPackageGeneration
            queuedPackageGeneration = 0
            if (generation > 0 && isReadyForTunnel()) {
                beginRestoreLocked(generation)
            } else {
                restorationRunning = false
                runningPackageGeneration = 0
                removeForegroundIfUnusedLocked()
                null
            }
        }
        if (serial != null) runRestore(true, generation, serial) else refusePackageRestore(generation)
        DobbyTileService.stateChanged(this)
    }

    private fun refusePackageRestore(generation: Long) {
        if (generation <= 0) return
        Thread({
            runCatching { PackageReplacedReceiver.refuseStart(applicationContext, generation) }
                .onFailure { NativeVpnBridge.recordNativeFailure(this, "vpn.package_restore.start_failed", it) }
        }, "dobby-vpn-restore-refused").start()
    }

    @Synchronized
    private fun finishRestoreSuccess(serial: Long, generation: Long) {
        if (retiring || shuttingDown || generation != 0L) return
        foregroundOwnership.restoreFinishedWithoutTunnel(vpnInterface != null || underlyingNetwork != null)
        if (serial == restoreNoticeSerial) restoreNoticeSerial++
        removeForegroundIfUnusedLocked()
    }

    @Synchronized
    internal fun finishRestoreFailure(serial: Long, failureCode: String, failureMessage: String) {
        if (retiring || shuttingDown) return
        if (serial == restoreNoticeSerial) {
            val benign = failureCode == "CANCELED" || failureCode == "STALE_GENERATION" ||
                (failureCode == "CONFLICT" && failureMessage == "automatic startup was superseded")
            if (!benign) {
                if (vpnInterface != null) redrawNotification()
                else postRestoreFailureNotification(this, failureCode)
            }
            restoreNoticeSerial++
        }
        foregroundOwnership.restoreFinishedWithoutTunnel(vpnInterface != null || underlyingNetwork != null)
        removeForegroundIfUnusedLocked()
    }

    private fun prepareCommandLocked(startId: Int): (Boolean) -> Unit {
        val token = foregroundOwnership.prepare()
        if (!foregroundReady) prepareForegroundStartId = startId
        return { keepPreparedService -> finishPrepareCommand(token, startId, keepPreparedService) }
    }

    @Synchronized
    private fun finishPrepareCommand(token: ForegroundOwnership.Preparation, startId: Int, keepPreparedService: Boolean) {
        val enteredForeground = prepareForegroundStartId == startId
        if (enteredForeground) prepareForegroundStartId = null
        foregroundOwnership.finishPrepareCommand(token, enteredForeground && !keepPreparedService && latestStartId == startId)
        removeForegroundIfUnusedLocked()
    }

    @Synchronized
    internal fun keepPreparedForeground() {
        prepareForegroundStartId = null
        retryForegroundStartId = null
        foregroundOwnership.keepPreparedForeground()
    }

    @Synchronized
    internal fun prepareStart(): ForegroundOwnership.Preparation? =
        if (isReadyForTunnel()) foregroundOwnership.prepare() else null

    @Synchronized
    internal fun cancelStart(preparation: ForegroundOwnership.Preparation) {
        foregroundOwnership.cancel(preparation)
        removeForegroundIfUnusedLocked()
    }

    @Synchronized
    internal fun submitStart(preparation: ForegroundOwnership.Preparation?): ForegroundOwnership.Submission? =
        if (isReadyForTunnel()) {
            foregroundOwnership.submit(preparation)?.also { goStopConfirmed = false }
        } else null

    @Synchronized
    internal fun finishStart(submission: ForegroundOwnership.Submission, owner: ForegroundOwnership.Accepted?) {
        foregroundOwnership.complete(submission, owner)
        if (owner != null) {
            goStopConfirmed = false
            // A terminal callback can precede the JNI reply, including failures before acquireTunnel.
            redrawNotification()
        }
        removeForegroundIfUnusedLocked()
    }

    private fun removeForegroundIfUnusedLocked() {
        if (retiring || shuttingDown) return
        val restorePending = restorationRunning || queuedPackageGeneration != 0L || foregroundOwnership.restorePending
        val resourcesHeld = vpnInterface != null || underlyingNetwork != null
        goStopConfirmed = foregroundOwnership.hasConfirmedStop && !restorePending && !resourcesHeld
        if (!foregroundReady) return
        val removal = foregroundOwnership.takeRemoval(restorePending, resourcesHeld) ?: return
        stopForeground(STOP_FOREGROUND_REMOVE)
        foregroundReady = false
        prepareForegroundStartId = null
        retryForegroundStartId = null
        // Keep the release receipt for native retries, but it no longer owns 101.
        if (lastCloseSucceeded == true) lastClosedForegroundConsumed = true
        if (removal == ForegroundOwnership.Removal.STOP_SERVICE && stopSelfResult(latestStartId)) retiring = true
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

    private fun matchesReleasedTunnel(sessionID: String, generation: Long): Boolean =
        generation >= 0 && sessionID == lastClosedSession && generation == lastClosedGeneration && lastCloseSucceeded == true

    @Synchronized
    fun publishState(
        sessionID: String,
        generation: Long,
        state: String,
        failureCode: String,
        logicalGeneration: Long = -1,
        sequence: Long = -1,
        terminalCleanup: Boolean = false,
        restorePending: Boolean = false,
    ) {
        val released = matchesReleasedTunnel(sessionID, generation)
        val ownsReleasedForeground = released && !lastClosedForegroundConsumed
        val hasLifecycleEvidence = logicalGeneration >= 0 && sequence >= 0
        if (hasLifecycleEvidence) {
            foregroundOwnership.observeSnapshot(
                ForegroundOwnership.Accepted(sessionID, logicalGeneration, sequence),
                terminalCleanup, restorePending, ownsDescriptor = false,
                ownsReleasedDescriptor = foregroundReady && state == "CONFIGURED" &&
                    activeSession == null && ownsReleasedForeground,
            )
            removeForegroundIfUnusedLocked()
        }
        val terminal = state == "IDLE" || state == "FAILED"
        if (terminal && foregroundOwnership.hasAcceptedStart) redrawNotification()
        val active = sessionID == activeSession && generation == activeGeneration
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
        } else if (terminal) {
            if (state == "FAILED" && released && runningPackageGeneration != 0L &&
                generation == packageRestorePreviousNetworkGeneration) return
            // Explicit Stop leaves this service reusable for the next Start.
            // A native release alone does not confirm the rest of Go's cleanup.
            // Reconciliation above may already have consumed this release.
            if ((!released || !lastClosedForegroundConsumed) && (!hasLifecycleEvidence || terminalCleanup)) {
                foregroundOwnership.tunnelReleased()
            }
            removeForegroundIfUnusedLocked()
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
            goStopConfirmed && !foregroundOwnership.hasSubmittedStart && vpnInterface == null && underlyingNetwork == null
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
        lastClosedForegroundConsumed = false
        return true
    }

    private fun ensureForeground() {
        vpnNotificationManager()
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
        if (!foregroundReady || retiring || notificationPending) return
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

    // Read off Go's callback and the service lock. Ownership changes require a
    // new action even when the visible state and retry text remain identical.
    private fun refreshNotification() {
        synchronized(this) {
            notificationPending = false
            if (!foregroundReady || retiring) return
        }
        val envelope = NativeGoSession.snapshot("")
        val snapshot = JSONObject(envelope)
        val session = decodeSessionSnapshot(snapshot, envelope)
        AutoConnectFailureStore.finishIfEnded(applicationContext, session)
        val retryAt = snapshot.getJSONObject("result").optLong("next_retry_at_unix_ms")
        synchronized(this) {
            if (!foregroundReady || retiring) return
            val terminal = session.cleanupComplete && !session.vpnActive && !session.recovering &&
                session.pendingTarget == null &&
                (session.state == "IDLE" || session.state == "CONFIGURED" || session.state == "FAILED")
            val ownsDescriptor = vpnInterface != null && activeSession == session.sessionId &&
                activeGeneration >= 0L && activeGeneration.toULong() == session.networkGeneration &&
                !session.recovering && session.pendingTarget == null
            foregroundOwnership.observeSnapshot(
                ForegroundOwnership.Accepted(session.sessionId, session.generation, session.sequence),
                terminal, session.serviceRestorePending, ownsDescriptor,
                ownsReleasedDescriptor = session.state == "CONFIGURED" && activeSession == null &&
                    !lastClosedForegroundConsumed && matchesReleasedTunnel(session.sessionId, session.networkGeneration.toLong()),
            )
            removeForegroundIfUnusedLocked()
            if (!foregroundReady) return
            shownState = session.state
            shownCanRetry = session.protectedFailure
            shownRetryAt = retryAt
            shownOwner = NotificationOwner(session.sessionId, session.generation,
                session.activationId?.takeIf { it > 0uL }?.toString())
            getSystemService(NotificationManager::class.java).notify(NOTIFICATION_ID, buildNotification())
        }
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.notification_updated",
            "state=${session.state} generation=${session.generation} retry=${session.protectedFailure} next_retry_at_unix_ms=$retryAt")
    }

    private fun notificationOwner(intent: Intent): NotificationOwner? {
        val sessionId = intent.getStringExtra(EXTRA_NOTIFICATION_SESSION) ?: return null
        if (!intent.hasExtra(EXTRA_NOTIFICATION_GENERATION)) return null
        return NotificationOwner(sessionId, intent.getLongExtra(EXTRA_NOTIFICATION_GENERATION, -1),
            intent.getStringExtra(EXTRA_NOTIFICATION_ACTIVATION))
    }

    // Retry repeats the current failed selection. Disconnect belongs only to
    // the displayed notification; Go decides whether that captured owner is stale.
    private fun runNotificationAction(retry: Boolean, owner: NotificationOwner?, startId: Int) {
        var skippedRetry = false
        val outcome = runCatching {
            if (!retry) {
                if (owner == null) "disconnect skipped: notification has no captured owner"
                else NativeVpnBridge.stopSelection(applicationContext, owner.sessionId, owner.generation, owner.activationId)
            } else {
                val envelope = NativeGoSession.snapshot("")
                val session = decodeSessionSnapshot(JSONObject(envelope), envelope)
                when {
                    session.protectedFailure && prepare(this) == null -> NativeVpnBridge.startSelection(
                        session.sessionId, session.sequence, session.activeMode, session.activeIndex, session.activeDigest, false,
                        retry = true,
                    )
                    else -> {
                        skippedRetry = true
                        "retry skipped: state=${session.state} can_retry=${session.protectedFailure}"
                    }
                }
            }
        }
        if (retry) finishNotificationRetry(startId, skippedRetry)
        NativeVpnBridge.recordServiceDiagnostic(this, "vpn.service.notification_action",
            "action=${if (retry) "retry" else "disconnect"} reply=${outcome.getOrNull()}", outcome.exceptionOrNull())
    }

    @Synchronized
    private fun finishNotificationRetry(startId: Int, skipped: Boolean) {
        if (retryForegroundStartId != startId) return
        retryForegroundStartId = null
        if (skipped && foregroundOwnership.requestRetryForegroundRemoval()) {
            removeForegroundIfUnusedLocked()
        }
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
        val channel = if (state == "FAILED") VPN_NOTIFICATION_CHANNEL else VPN_STATUS_NOTIFICATION_CHANNEL
        val builder = Notification.Builder(this, channel)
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
        // The first foreground notification can precede any Go snapshot. Until
        // the notifier captures an owner it must not offer an unscoped Stop.
        if (state != "STOPPING") shownOwner?.let {
            builder.addAction(notificationAction(getString(R.string.vpn_notification_disconnect), ACTION_DISCONNECT, 2, it))
        }
        return builder.build()
    }

    private fun notificationAction(title: String, action: String, requestCode: Int, owner: NotificationOwner? = null): Notification.Action {
        val intent = Intent(this, DobbyVpnService::class.java).setAction(action)
        if (owner != null) {
            // Extras are not part of PendingIntent identity. A successor must
            // neither reuse A's extras nor update an already delivered A action.
            intent.data = Uri.Builder().scheme("dobby-vpn").authority("notification-disconnect")
                .appendPath(owner.sessionId).appendPath(owner.generation.toString())
                .appendPath(owner.activationId ?: "none").build()
            intent.putExtra(EXTRA_NOTIFICATION_SESSION, owner.sessionId)
            intent.putExtra(EXTRA_NOTIFICATION_GENERATION, owner.generation)
            owner.activationId?.let { intent.putExtra(EXTRA_NOTIFICATION_ACTIVATION, it) }
        }
        val pending = PendingIntent.getService(this, requestCode, intent, PendingIntent.FLAG_IMMUTABLE)
        return Notification.Action.Builder(null, title, pending).build()
    }
}
