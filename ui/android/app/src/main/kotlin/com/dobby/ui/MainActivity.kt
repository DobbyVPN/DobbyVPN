package com.dobby.ui

import android.content.pm.PackageManager
import android.os.Build
import android.content.ClipData
import android.content.ClipboardManager
import android.content.ClipDescription
import android.content.Intent
import android.graphics.Color
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.Process
import android.os.SystemClock
import android.os.Trace
import android.util.Log
import android.view.View
import android.view.ViewTreeObserver
import androidx.activity.ComponentActivity
import androidx.activity.SystemBarStyle
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.contract.ActivityResultContracts
import androidx.core.content.FileProvider
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.setValue
import androidx.compose.ui.graphics.toArgb
import androidx.lifecycle.ViewModel
import androidx.lifecycle.ViewModelProvider
import com.dobby.nativebridge.LogUploader
import com.dobby.nativebridge.NativeGoSession
import com.dobby.nativebridge.NativeVpnBridge
import com.dobby.presentation.AppInUse
import com.dobby.presentation.AutoConnectFailureNotice
import com.dobby.presentation.ConsentRecovery
import com.dobby.presentation.DiagnosticRedaction
import com.dobby.presentation.LoadTrigger
import com.dobby.presentation.PendingConsent
import com.dobby.presentation.LogFollowState
import com.dobby.presentation.LogHighlight
import com.dobby.presentation.LogUploadPresentation
import com.dobby.presentation.logHighlightForLevel
import com.dobby.presentation.UploadAnnouncements
import com.dobby.presentation.PermissionSnapshot
import com.dobby.presentation.PermissionTarget
import com.dobby.presentation.PermissionTargetFence
import com.dobby.presentation.SubscriptionLoadCoordinator
import com.dobby.presentation.CallbackLifetime
import com.dobby.presentation.SelectionAdmission
import com.dobby.presentation.SubscriptionRefresh
import com.dobby.presentation.SubscriptionRequest
import com.dobby.presentation.UiOperationDiagnostics
import com.dobby.presentation.forgetClearedDismissals
import com.dobby.presentation.sessionFailureVisible
import com.dobby.presentation.subscriptionLoadError
import com.dobby.vpn.BuildConfig
import com.dobby.vpn.R
import org.json.JSONObject
import java.io.File
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

private const val SOURCE_EDITOR_STATE = "com.dobby.ui.SOURCE_EDITOR_STATE"
private const val SOURCE_TEXT = "source"
private const val SOURCE_DIRTY = "dirty"
private const val SOURCE_LOAD_ERROR = "load_error"
private const val SOURCE_LOAD_ERROR_INLINE = "load_error_inline"
private const val SOURCE_LOAD_PENDING = "load_pending"
private const val SOURCE_MANUAL_SNAPSHOT = "manual_snapshot"

internal data class FrozenLogViewState(
    val entries: List<LogEntry>,
    val scrollY: Int,
    val clearBoundary: Map<String, Long>,
)

internal class RetainedLogViewModel : ViewModel() {
    var frozenView: FrozenLogViewState? = null
    val exportWorker = Executors.newSingleThreadExecutor()
    var exportPreparing = false
    var exportFeedbackRestored = false
    var exportDialogOwner: LogDialogOwner? = null
    var exportError = ""
    var exportFile: File? = null
    var exportLaunched = false
    var exportReturned = false
    var exportDeparted = false
    var exportOwnerCleared = false
    var exportContext: android.content.Context? = null
    override fun onCleared() {
        exportOwnerCleared = true
        val context = exportContext
        val archive = exportFile
        exportFile = null
        if (context != null && archive != null) {
            try { NativeVpnBridge.deleteLogExport(context, archive) }
            catch (failure: Exception) { NativeVpnBridge.recordDiagnostic(context, "logs.export_cleanup_failed", "Diagnostic archive owner cleanup failed", failure) }
        }
        exportWorker.shutdown()
    }
}

class MainActivity : ComponentActivity() {
    companion object {
        private const val LOG_VIEW_STATE = "com.dobby.ui.LOG_VIEW_STATE"
        private const val DISMISSED_ERRORS = "com.dobby.ui.DISMISSED_ERRORS"
        private const val PENDING_CONSENT = "com.dobby.ui.PENDING_CONSENT"
        private const val PENDING_IMPORT = "com.dobby.ui.PENDING_IMPORT"
        private const val AUTO_FAILURE_DIALOG_OWNER = "com.dobby.ui.AUTO_FAILURE_DIALOG_OWNER"
        private const val UPLOADED_REFERENCE = "com.dobby.ui.UPLOADED_REFERENCE"
        private const val UPLOAD_IN_FLIGHT = "com.dobby.ui.UPLOAD_IN_FLIGHT"
        private const val UPLOAD_DIALOG_OWNER = "com.dobby.ui.UPLOAD_DIALOG_OWNER"
        private const val EXPORT_DIALOG_OWNER = "com.dobby.ui.EXPORT_DIALOG_OWNER"
        private const val EXPORT_ERROR = "com.dobby.ui.EXPORT_ERROR"
        private const val EXPORT_NAME = "com.dobby.ui.EXPORT_NAME"
        private const val EXPORT_LAUNCHED = "com.dobby.ui.EXPORT_LAUNCHED"
        private const val EXPORT_RETURNED = "com.dobby.ui.EXPORT_RETURNED"
        private const val EXPORT_DEPARTED = "com.dobby.ui.EXPORT_DEPARTED"
        internal const val CONNECTION_CONTROLS_DESCRIPTION = "Connection controls"

        @Volatile
        @JvmField
        var current: MainActivity? = null
    }

    private val startupDiagnostics = UiOperationDiagnostics(
        clockNs = { SystemClock.elapsedRealtimeNanos() },
        emit = ::recordStartupObservation,
        beginTrace = { operation -> Trace.beginSection("DobbyVPN.$operation") },
        endTrace = { Trace.endSection() },
        reportFailure = ::reportStartupDiagnosticFailure,
    )
    private lateinit var controller: SessionController
    private lateinit var retainedLogViewModel: RetainedLogViewModel
    private var startupDiagnosticsDisposed = false
    private var firstFrameView: View? = null
    private var firstPreDrawListener: ViewTreeObserver.OnPreDrawListener? = null
    private var firstOnDrawListener: ViewTreeObserver.OnDrawListener? = null
    private var firstPreDrawSeen = false
    private var firstOnDrawSeen = false
    private var activityResumed = false
    private val exportLauncher = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) {
        retainedLogViewModel.exportReturned = true
        advanceLogExport()
    }
    // A notification posted before the grant stays hidden, so it is redrawn.
    private val notificationPermissionLauncher = registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
        NativeVpnBridge.recordDiagnostic(this, "vpn.permission.notification_result", "granted=$granted")
        if (granted) NativeVpnBridge.redrawNotification()
    }

    // Android 13+ hides the VPN notification without POST_NOTIFICATIONS. The
    // app asks once, the first time a connection is allowed to start; a
    // refusal changes nothing else and is never asked again.
    internal fun offerNotificationPermissionOnce() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) return
        if (checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED) return
        val asked = getSharedPreferences("notification-permission", MODE_PRIVATE)
        if (asked.getBoolean("asked", false)) return
        asked.edit().putBoolean("asked", true).apply()
        NativeVpnBridge.recordDiagnostic(this, "vpn.permission.notification_requested", "Requesting optional notification permission")
        notificationPermissionLauncher.launch(android.Manifest.permission.POST_NOTIFICATIONS)
    }

    private val vpnConsentLauncher = registerForActivityResult(
        ActivityResultContracts.StartActivityForResult()
    ) { result ->
        val granted = result.resultCode == android.app.Activity.RESULT_OK
        // Always release the bridge's consent slot; a recreated Activity's request was cancelled.
        NativeVpnBridge.consentResult(granted)
        if (::controller.isInitialized) controller.consentReturned(granted)
    }

    override fun onWindowFocusChanged(hasFocus: Boolean) {
        val startedNs = SystemClock.elapsedRealtimeNanos()
        val pid = Process.myPid()
        val tid = Process.myTid()
        var traceStarted = false
        try {
            Trace.beginSection("DobbyVPN.onWindowFocusChanged hasFocus=$hasFocus")
            traceStarted = true
        } catch (diagnosticFailure: Exception) {
            reportFocusDiagnosticFailure("Trace.beginSection", diagnosticFailure)
        }

        var callbackFailure: Throwable? = null
        try {
            recordWindowFocusDiagnostic("entry", hasFocus, pid, tid, startedNs)
            super.onWindowFocusChanged(hasFocus)
            if (!hasFocus && ::retainedLogViewModel.isInitialized && retainedLogViewModel.exportLaunched)
                retainedLogViewModel.exportDeparted = true
            if (hasFocus && ::retainedLogViewModel.isInitialized) advanceLogExport()
        } catch (failure: Throwable) {
            callbackFailure = failure
            throw failure
        } finally {
            val finishedNs = SystemClock.elapsedRealtimeNanos()
            val failure = callbackFailure
            try {
                recordWindowFocusDiagnostic(
                    if (failure == null) "complete" else "error",
                    hasFocus,
                    pid,
                    tid,
                    startedNs,
                    finishedNs,
                    failure,
                )
            } finally {
                if (traceStarted) {
                    try {
                        Trace.endSection()
                    } catch (diagnosticFailure: Exception) {
                        reportFocusDiagnosticFailure("Trace.endSection", diagnosticFailure, failure)
                    }
                }
            }
        }
    }

    private fun recordWindowFocusDiagnostic(
        phase: String,
        hasFocus: Boolean,
        pid: Int,
        tid: Int,
        startedNs: Long,
        finishedNs: Long? = null,
        callbackFailure: Throwable? = null,
    ) {
        try {
            val message = buildString {
                append("callback=MainActivity.onWindowFocusChanged phase=$phase")
                append(" has_focus=$hasFocus pid=$pid tid=$tid")
                append(" started_elapsed_realtime_ns=$startedNs")
                if (finishedNs != null) {
                    append(" finished_elapsed_realtime_ns=$finishedNs")
                    append(" duration_ns=${finishedNs - startedNs}")
                }
            }
            NativeVpnBridge.recordDiagnostic(this, "ui.focus", message, callbackFailure, level = "DEBUG")
        } catch (diagnosticFailure: Exception) {
            reportFocusDiagnosticFailure("ui.focus $phase", diagnosticFailure, callbackFailure)
        }
    }

    private fun reportFocusDiagnosticFailure(
        operation: String,
        diagnosticFailure: Exception,
        callbackFailure: Throwable? = null,
    ) {
        if (callbackFailure != null && callbackFailure !== diagnosticFailure) {
            callbackFailure.addSuppressed(diagnosticFailure)
        }
        try {
            Log.e("DobbyVPN", "Android window-focus diagnostic failed during $operation", diagnosticFailure)
        } catch (loggingFailure: Exception) {
            if (callbackFailure != null && callbackFailure !== loggingFailure) {
                callbackFailure.addSuppressed(loggingFailure)
            }
            System.err.println(
                "Android window-focus diagnostic failed during $operation: " +
                    diagnosticFailure.stackTraceToString() + " (Logcat fallback failed: " +
                    loggingFailure.stackTraceToString() + ")",
            )
        }
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        startupDiagnostics.observe("MainActivity.onCreate") {
            startupDiagnostics.observe("MainActivity.onCreate.super") {
                super.onCreate(savedInstanceState)
            }
            enableEdgeToEdge(
                statusBarStyle = SystemBarStyle.light(Color.TRANSPARENT, Color.TRANSPARENT),
                navigationBarStyle = SystemBarStyle.light(Color.TRANSPARENT, Color.TRANSPARENT),
            )
            current = this
            val backendFailure = try {
                startupDiagnostics.observe("MainActivity.onCreate.nativeGoSessionAttach") {
                    NativeGoSession.attach(this)
                }
                null
            } catch (failure: Throwable) {
                failure
            }
            if (backendFailure != null) {
                NativeVpnBridge.recordNativeFailure(this, "go.attach_failed", backendFailure)
            }
            retainedLogViewModel = ViewModelProvider(this)[RetainedLogViewModel::class.java]
            retainedLogViewModel.exportContext = applicationContext
            if (!retainedLogViewModel.exportFeedbackRestored) {
                retainedLogViewModel.exportFeedbackRestored = true
                retainedLogViewModel.exportDialogOwner = LogDialogOwner.restore(savedInstanceState?.getBundle(EXPORT_DIALOG_OWNER))
                retainedLogViewModel.exportError = savedInstanceState?.getString(EXPORT_ERROR).orEmpty()
            }
            if (retainedLogViewModel.exportFile == null && !retainedLogViewModel.exportPreparing) {
                savedInstanceState?.getString(EXPORT_NAME)?.let { name ->
                    val restored = NativeVpnBridge.ownedLogExport(this, name)
                    if (restored != null && restored.isFile) {
                        retainedLogViewModel.exportFile = restored
                        retainedLogViewModel.exportLaunched = savedInstanceState?.getBoolean(EXPORT_LAUNCHED) == true
                        retainedLogViewModel.exportReturned = savedInstanceState?.getBoolean(EXPORT_RETURNED) == true
                        retainedLogViewModel.exportDeparted = savedInstanceState?.getBoolean(EXPORT_DEPARTED) == true
                    }
                }
            }
            if (!retainedLogViewModel.exportPreparing) {
                try { NativeVpnBridge.cleanupLogExports(this, retainedLogViewModel.exportFile?.name) }
                catch (failure: Exception) { NativeVpnBridge.recordDiagnostic(this, "logs.export_cleanup_failed", "Diagnostic archive cleanup failed", failure) }
            }
            startupDiagnostics.observe("MainActivity.onCreate.sessionControllerInitialization") {
                controller = SessionController(
                    this,
                    savedInstanceState?.getBundle(LOG_VIEW_STATE),
                    savedInstanceState?.getBundle(SOURCE_EDITOR_STATE),
                    retainedLogViewModel,
                    ViewModelProvider(this)[RetainedSubscriptionRefresh::class.java],
                    savedInstanceState?.getStringArrayList(DISMISSED_ERRORS).orEmpty().toSet(),
                    restoredConsent = savedInstanceState?.getBundle(PENDING_CONSENT)?.toPendingConsent(),
                    restoredAutoFailureOwner = LogDialogOwner.restore(savedInstanceState?.getBundle(AUTO_FAILURE_DIALOG_OWNER)),
                    backendAvailable = backendFailure == null,
                    backendUnavailableMessage = backendFailure?.message.orEmpty(),
                )
                updateLogExportPresentation()
                if (savedInstanceState == null && intent?.action == Intent.ACTION_VIEW) {
                    controller.importLink(intent.dataString.orEmpty())
                }
                savedInstanceState?.getString(PENDING_IMPORT)?.let(controller::restorePendingImport)
                // Rotation, dark mode or locale recreate the activity; the number stays until Close.
                // A fresh launch has no saved state, so nothing comes back after a restart.
                if (savedInstanceState == null) controller.forgetUploadResult()
                // An upload that finished after the state was saved (app in the background) wins.
                else if (!controller.restoreUploadResult()) {
                    val owner = LogDialogOwner.restore(savedInstanceState.getBundle(UPLOAD_DIALOG_OWNER))
                    savedInstanceState.getString(UPLOADED_REFERENCE)?.let { controller.restoreUploadedReference(it, owner) }
                    // The recreation cancelled a running upload; say so instead of dropping the line.
                    if (savedInstanceState.getBoolean(UPLOAD_IN_FLIGHT)) controller.reportInterruptedUpload(owner)
                }
            }
            startupDiagnostics.observe("MainActivity.onCreate.setContent") {
                setContent { DobbyApp(controller) }
            }
            installFirstFrameDiagnostics()
        }
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        if (::retainedLogViewModel.isInitialized) {
            retainedLogViewModel.exportFile?.let { outState.putString(EXPORT_NAME, it.name) }
            outState.putBoolean(EXPORT_LAUNCHED, retainedLogViewModel.exportLaunched)
            outState.putBoolean(EXPORT_RETURNED, retainedLogViewModel.exportReturned)
            outState.putBoolean(EXPORT_DEPARTED, retainedLogViewModel.exportDeparted)
            outState.putBundle(EXPORT_DIALOG_OWNER, retainedLogViewModel.exportDialogOwner?.toBundle())
            outState.putString(EXPORT_ERROR, retainedLogViewModel.exportError)
        }
        if (::controller.isInitialized) {
            controller.saveLogViewState()?.let { outState.putBundle(LOG_VIEW_STATE, it) }
            controller.saveSourceEditorState()?.let { outState.putBundle(SOURCE_EDITOR_STATE, it) }
                ?: outState.remove(SOURCE_EDITOR_STATE)
            outState.putStringArrayList(DISMISSED_ERRORS, ArrayList(controller.dismissedErrors))
            controller.pendingConsent()?.let { outState.putBundle(PENDING_CONSENT, it.toBundle()) }
                ?: outState.remove(PENDING_CONSENT)
            controller.state.pendingImport?.let { outState.putString(PENDING_IMPORT, it) } ?: outState.remove(PENDING_IMPORT)
            controller.state.uploadedReference.takeIf(String::isNotEmpty)?.let { outState.putString(UPLOADED_REFERENCE, it) }
                ?: outState.remove(UPLOADED_REFERENCE)
            outState.putBoolean(UPLOAD_IN_FLIGHT, controller.state.uploadingLogs)
            outState.putBundle(AUTO_FAILURE_DIALOG_OWNER, controller.savedAutoFailureOwner?.toBundle())
            outState.putBundle(UPLOAD_DIALOG_OWNER, controller.state.uploadDialogOwner?.toBundle())
        }
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        if (intent.action == Intent.ACTION_VIEW) controller.importLink(intent.dataString.orEmpty())
    }

    override fun onStart() {
        startupDiagnostics.observe("MainActivity.onStart") {
            super.onStart()
            if (::controller.isInitialized) controller.setVisible(true)
        }
    }

    override fun onResume() {
        startupDiagnostics.observe("MainActivity.onResume") {
            super.onResume()
            activityResumed = true
            if (::retainedLogViewModel.isInitialized) advanceLogExport()
        }
    }

    override fun onStop() {
        if (::controller.isInitialized) controller.setVisible(false)
        super.onStop()
    }

    override fun onPause() {
        activityResumed = false
        if (::retainedLogViewModel.isInitialized && retainedLogViewModel.exportLaunched)
            retainedLogViewModel.exportDeparted = true
        super.onPause()
    }

    internal fun beginLogExport(dialogOwner: LogDialogOwner? = null) {
        val owner = retainedLogViewModel
        if (owner.exportPreparing || owner.exportFile != null) return
        owner.exportDialogOwner = dialogOwner
        owner.exportError = ""
        owner.exportPreparing = true
        updateLogExportPresentation()
        val app = applicationContext
        try { owner.exportWorker.execute {
            val result = runCatching { NativeVpnBridge.prepareLogExport(app) }
            Handler(Looper.getMainLooper()).post {
                owner.exportPreparing = false
                val archive = result.getOrNull()
                if (owner.exportOwnerCleared && archive != null) {
                    try { NativeVpnBridge.deleteLogExport(app, archive) }
                    catch (failure: Exception) { NativeVpnBridge.recordDiagnostic(app, "logs.export_cleanup_failed", "Late diagnostic archive cleanup failed", failure) }
                    return@post
                }
                owner.exportFile = archive
                val activity = current?.takeIf { it.retainedLogViewModel === owner }
                if (result.isFailure) {
                    NativeVpnBridge.recordDiagnostic(app, "logs.export_failed", "Diagnostic archive preparation failed", result.exceptionOrNull())
                    owner.exportError = "Android could not export diagnostics. See logs for details."
                    activity?.updateLogExportPresentation()
                } else activity?.advanceLogExport()
            }
        } } catch (failure: java.util.concurrent.RejectedExecutionException) {
            owner.exportPreparing = false
            NativeVpnBridge.recordDiagnostic(app, "logs.export_failed", "Diagnostic archive preparation could not start", failure)
            owner.exportError = "Android could not export diagnostics. See logs for details."
            updateLogExportPresentation()
        }
    }

    private fun advanceLogExport() {
        if (!activityResumed || !hasWindowFocus() || !::controller.isInitialized) return
        val owner = retainedLogViewModel
        val archive = owner.exportFile ?: return
        if (owner.exportReturned && owner.exportDeparted) {
            releaseLogExport(archive)
        } else if (!owner.exportLaunched) {
            try {
                val uri = FileProvider.getUriForFile(this, "$packageName.fileprovider", archive)
                val share = Intent(Intent.ACTION_SEND).setType("application/gzip")
                    .putExtra(Intent.EXTRA_STREAM, uri).addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                share.clipData = ClipData.newUri(contentResolver, "DobbyVPN logs", uri)
                owner.exportLaunched = true
                exportLauncher.launch(Intent.createChooser(share, "Send over…"))
                NativeVpnBridge.recordDiagnostic(this, "logs.export_started", "Diagnostic export share chooser opened")
            } catch (failure: Exception) {
                NativeVpnBridge.recordDiagnostic(this, "logs.export_failed", "Diagnostic export chooser failed", failure)
                releaseLogExport(archive, "Android could not export diagnostics. See logs for details.")
            }
        }
    }

    private fun releaseLogExport(archive: File, message: String = "") {
        try { NativeVpnBridge.deleteLogExport(this, archive) }
        catch (failure: Exception) { NativeVpnBridge.recordDiagnostic(this, "logs.export_cleanup_failed", "Diagnostic archive cleanup failed", failure) }
        retainedLogViewModel.exportFile = null
        retainedLogViewModel.exportLaunched = false
        retainedLogViewModel.exportReturned = false
        retainedLogViewModel.exportDeparted = false
        retainedLogViewModel.exportError = message
        updateLogExportPresentation()
    }

    private fun updateLogExportPresentation() {
        val owner = retainedLogViewModel
        controller.setExportingLogs(owner.exportPreparing || owner.exportFile != null, owner.exportError, owner.exportDialogOwner)
    }

    internal fun launchVpnConsent(permission: Intent) {
        if (::controller.isInitialized) controller.consentLaunched()
        vpnConsentLauncher.launch(permission)
    }

    override fun onDestroy() {
        try {
            if (::controller.isInitialized) controller.close()
            if (current === this) current = null
            super.onDestroy()
        } finally {
            cleanupFirstFrameDiagnostics()
        }
    }

    private fun recordStartupObservation(observation: UiOperationDiagnostics.Observation) {
        val mainThread = Looper.myLooper() === Looper.getMainLooper()
        val observerBoundary = observation.operation.contains("Callback")
        val mainQueueReturn = observation.operation.endsWith("firstFrameMainQueueReturn")
        val finishedNs = observation.finishedNs
        val message = buildString {
            append("operation=${observation.operation} phase=${observation.phase}")
            append(" outcome=${when (observation.phase) {
                "entry" -> "running"
                "complete" -> "complete"
                "error" -> "error"
                else -> observation.phase
            }}")
            append(" pid=${Process.myPid()} tid=${Process.myTid()} is_main_thread=$mainThread")
            append(" started_elapsed_realtime_ns=${observation.startedNs.takeIf { it >= 0 } ?: "unavailable"}")
            if (finishedNs != null) {
                append(" finished_elapsed_realtime_ns=$finishedNs")
                if (observation.startedNs >= 0) {
                    append(" duration_ns=${finishedNs - observation.startedNs}")
                } else {
                    append(" duration_ns=unavailable")
                }
            } else if (observation.phase != "entry") {
                append(" finished_elapsed_realtime_ns=unavailable duration_ns=unavailable")
            }
            if (observerBoundary) append(" measurement=observer_callback_boundary gpu_wait_included=false")
            if (mainQueueReturn) append(" measurement=main_queue_return_boundary gpu_wait_included=false")
        }
        NativeVpnBridge.recordDiagnostic(this, "ui.startup", message, observation.failure, level = "DEBUG")
    }

    private fun reportStartupDiagnosticFailure(
        context: String,
        diagnosticFailure: Throwable,
        primaryFailure: Throwable?,
    ) {
        try {
            Log.e("DobbyVPN", "Android startup diagnostic failed during $context", diagnosticFailure)
        } catch (loggingFailure: Throwable) {
            if (diagnosticFailure !== loggingFailure) {
                try {
                    diagnosticFailure.addSuppressed(loggingFailure)
                } catch (_: Throwable) {
                }
            }
            if (primaryFailure != null && primaryFailure !== loggingFailure) {
                try {
                    primaryFailure.addSuppressed(loggingFailure)
                } catch (_: Throwable) {
                }
            }
            try {
                System.err.println(
                    "Android startup diagnostic failed during $context: " +
                        diagnosticFailure.stackTraceToString() + " (Log.e fallback failed: " +
                        loggingFailure.stackTraceToString() + ")",
                )
            } catch (_: Throwable) {
            }
        }
    }

    private fun safelyObserveStartupCallback(operation: String, callback: () -> Unit) {
        try {
            startupDiagnostics.observe(operation, callback)
        } catch (failure: Throwable) {
            reportStartupDiagnosticFailure("observer callback $operation", failure, null)
        }
    }

    private fun installFirstFrameDiagnostics() {
        if (startupDiagnosticsDisposed) return
        try {
            val decor = window.decorView
            val observer = decor.viewTreeObserver
            if (!observer.isAlive) {
                reportStartupDiagnosticFailure(
                    "installing first-frame callbacks",
                    IllegalStateException("decor ViewTreeObserver is not alive"),
                    null,
                )
                return
            }
            val preDrawListener = ViewTreeObserver.OnPreDrawListener {
                if (startupDiagnosticsDisposed || firstPreDrawSeen) return@OnPreDrawListener true
                firstPreDrawSeen = true
                safelyObserveStartupCallback("MainActivity.firstPreDrawCallback") { removeFirstPreDrawListener() }
                true
            }
            val onDrawListener = ViewTreeObserver.OnDrawListener {
                if (!startupDiagnosticsDisposed && !firstOnDrawSeen) {
                    firstOnDrawSeen = true
                    safelyObserveStartupCallback("MainActivity.firstOnDrawCallback") {
                        postFirstFrameMainQueueReturn(decor)
                    }
                }
            }
            firstFrameView = decor
            firstPreDrawListener = preDrawListener
            observer.addOnPreDrawListener(preDrawListener)
            firstOnDrawListener = onDrawListener
            observer.addOnDrawListener(onDrawListener)
        } catch (failure: Throwable) {
            cleanupFirstFrameDiagnostics()
            reportStartupDiagnosticFailure("installing first-frame callbacks", failure, null)
        }
    }

    private fun postFirstFrameMainQueueReturn(decor: View) {
        try {
            val posted = decor.post {
                if (!startupDiagnosticsDisposed) {
                    safelyObserveStartupCallback("MainActivity.firstFrameMainQueueReturn") { }
                }
                removeFirstOnDrawListener()
            }
            if (!posted) {
                reportStartupDiagnosticFailure(
                    "posting first main-queue-return callback",
                    IllegalStateException("decor.post returned false"),
                    null,
                )
            }
        } catch (failure: Throwable) {
            reportStartupDiagnosticFailure("posting first main-queue-return callback", failure, null)
        }
    }

    private fun removeFirstPreDrawListener() {
        val view = firstFrameView
        val listener = firstPreDrawListener
        if (view != null && listener != null) {
            try {
                val observer = view.viewTreeObserver
                if (observer.isAlive) {
                    observer.removeOnPreDrawListener(listener)
                    firstPreDrawListener = null
                }
            } catch (failure: Throwable) {
                reportStartupDiagnosticFailure("removing first pre-draw listener", failure, null)
            }
        }
    }

    private fun removeFirstOnDrawListener() {
        val view = firstFrameView
        val listener = firstOnDrawListener
        if (view != null && listener != null) {
            try {
                val observer = view.viewTreeObserver
                if (observer.isAlive) {
                    observer.removeOnDrawListener(listener)
                    firstOnDrawListener = null
                }
            } catch (failure: Throwable) {
                reportStartupDiagnosticFailure("removing first on-draw listener", failure, null)
            }
        }
    }

    private fun cleanupFirstFrameDiagnostics() {
        startupDiagnosticsDisposed = true
        removeFirstPreDrawListener()
        removeFirstOnDrawListener()
        firstFrameView = null
    }
}

internal data class ProfileData(val index: Int, val description: String, val protocol: String) {
    val name: String get() = description.ifBlank { "Profile ${index + 1}" }
}
internal data class SelectionData(val digest: String, val mode: String, val index: Int)

internal enum class ProfileStatus(val label: String) {
    CONNECTING("connecting"), CONNECTED("connected"), RECONNECTING("reconnecting"), STOPPING("stopping"), FAILED("failed")
}

// Profile indexes are never negative; -1 stands for auto-select.
private fun PendingConsent.toBundle() = Bundle().apply {
    putInt("index", index ?: -1)
    putBoolean("retry", retry)
    putString("sessionId", sessionId)
    putString("digest", digest)
    putLong("generation", generation)
    putBoolean("granted", granted)
}

private fun Bundle.toPendingConsent() = PendingConsent(
    index = getInt("index", -1).takeIf { it >= 0 },
    retry = getBoolean("retry"),
    sessionId = getString("sessionId").orEmpty(),
    digest = getString("digest").orEmpty(),
    generation = getLong("generation"),
    granted = getBoolean("granted"),
)

private data class PendingPermissionAction(
    val session: SessionData,
    val selection: SelectionData,
    val fence: PermissionTarget,
    val retry: Boolean = false,
)
internal data class PublicIPMeasurement(val state: String = "", val value: String = "")

/// How one side of the public-address line is shown: the address, "…" while
/// it is being measured, or "—" when it could not be measured or is not
/// measured (for example while an automatic retry waits).
internal fun displayPublicIP(measurement: PublicIPMeasurement): String = when (measurement.state) {
    "observed" -> measurement.value
    "measuring" -> "…"
    else -> "—"
}

/// The same side in words, for TalkBack.
internal fun spokenPublicIP(measurement: PublicIPMeasurement): String = when (measurement.state) {
    "observed" -> measurement.value
    "measuring" -> "Measuring…"
    "unavailable" -> "Unavailable"
    else -> "—"
}

internal data class SessionData(
    val sessionId: String = "",
    val sequence: Long = 0,
    val generation: Long = 0,
    val networkGeneration: ULong = 0uL,
    val vpnActive: Boolean = false,
    val canRetry: Boolean = false,
    val state: String = "IDLE",
    val primaryAction: String = "NONE",
    val configured: Boolean = false,
    val logsUploadAvailable: Boolean = false,
    val sourceUrl: String = "",
    val digest: String = "",
    val profiles: List<ProfileData> = emptyList(),
    val activeDigest: String = "",
    val activeMode: String = "",
    val activeIndex: Int = 0,
    val activeProfileIndex: Int = -1,
    val pendingTarget: SelectionData? = null,
    val canSwitch: Boolean = false,
    val activeProfile: ProfileData? = null,
    val recovering: Boolean = false,
    val serviceRestorePending: Boolean = false,
    val cleanupComplete: Boolean = true,
    val failure: String = "",
    val failureCode: String = "",
    val sourceError: String = "",
    val offlineAcceptedAt: String = "",
    val savedProfilesVisible: Boolean = false,
    val publicIPPresent: Boolean = false,
    val publicIPBefore: PublicIPMeasurement = PublicIPMeasurement(),
    val publicIPAfter: PublicIPMeasurement = PublicIPMeasurement(),
    val activationId: ULong? = null,
    val failureAcknowledged: Boolean = false,
    val failureProfile: ProfileData? = null,
) {
    // A user Retry can be accepted for the saved active selection after the loaded inventory changes.
    fun exhaustedAuto(retryDigest: String?): Boolean =
        state == "FAILED" && activeMode == "AUTO_SELECT" && failureCode == "PROBE_FAILED" &&
            activeDigest.isNotEmpty() && activeDigest == (retryDigest ?: digest) && !failureAcknowledged &&
            pendingTarget == null && !recovering && !serviceRestorePending

    val protectedFailure: Boolean
        get() = state == "FAILED" && vpnActive && canRetry && primaryAction == "RETRY" && !cleanupComplete

    val hasUnacknowledgedTerminalFailure: Boolean
        get() = generation > 0 && failure.isNotEmpty() && !failureAcknowledged &&
            cleanupComplete && !vpnActive && (state == "IDLE" || state == "FAILED")
}

internal data class AutoFailureUploadTarget(val sessionId: String, val activationId: ULong, val digest: String) {
    fun matches(snapshot: SessionData): Boolean =
        digest.isNotEmpty() && snapshot.sessionId == sessionId && snapshot.activationId == activationId &&
            snapshot.activeMode == "AUTO_SELECT" && (snapshot.state == "FAILED" || snapshot.state == "PROBING") &&
            snapshot.activeDigest == digest && snapshot.digest == digest && snapshot.logsUploadAvailable &&
            !snapshot.failureAcknowledged && !snapshot.serviceRestorePending && snapshot.pendingTarget == null
}

private fun SessionData.permissionSnapshot(
    sourceRevision: Long,
    sourceDirty: Boolean,
) = PermissionSnapshot(
    sessionId = sessionId,
    digest = digest,
    generation = generation,
    sourceRevision = sourceRevision,
    sourceDirty = sourceDirty,
    hasPendingTarget = pendingTarget != null,
    primaryAction = primaryAction,
    canSwitch = canSwitch,
)

internal data class ScreenState(
    val session: SessionData = SessionData(),
    val source: String = "",
    val sourceDirty: Boolean = false,
    val loading: Boolean = false,
    val refreshingSubscription: Boolean = false,
    val subscriptionReadBackPending: Boolean = false,
    val subscriptionNotice: SubscriptionRefresh.Notice? = null,
    val confirmedManualRejection: SubscriptionRefresh.Owner? = null,
    val loadError: String = "",
    val loadErrorInline: Boolean = false,
    val canPaste: Boolean = false,
    val busy: Boolean = false,
    val waitingForVpnPermission: Boolean = false,
    val error: String = "",
    val sourceErrorSessionId: String? = null,
    val connectionError: String = "",
    val logs: List<LogEntry> = emptyList(),
    val clearRevision: Int = 0,
    val logsError: String = "",
    val logExportError: String = "",
    val exportDialogOwner: LogDialogOwner? = null,
    val uploadDialogOwner: LogDialogOwner? = null,
    val uploadError: String = "",
    val exportingLogs: Boolean = false,
    val uploadingLogs: Boolean = false,
    val uploadedReference: String = "",
    // An import link waits here until the user confirms that it may replace the saved subscription.
    val pendingImport: String? = null,
) {
    val sourceBlocksInventory get() = loading || (sourceDirty && loadError.isEmpty() && confirmedManualRejection == null)
    val logUpload get() = LogUploadPresentation(session.logsUploadAvailable, uploadingLogs)

    fun forLogDialog(owner: LogDialogOwner): ScreenState = copy(
        logExportError = logExportError.takeIf { exportDialogOwner == owner }.orEmpty(),
        uploadedReference = uploadedReference.takeIf { uploadDialogOwner == owner }.orEmpty(),
        uploadError = uploadError.takeIf { uploadDialogOwner == owner }.orEmpty(),
        uploadingLogs = uploadingLogs && uploadDialogOwner == owner,
    )
}

internal class SessionController(
    private val activity: MainActivity,
    private var restoredLogViewState: Bundle? = null,
    restoredSourceEditorState: Bundle? = null,
    private val retainedLogViewModel: RetainedLogViewModel,
    private val retainedSubscription: RetainedSubscriptionRefresh,
    restoredDismissedErrors: Set<String> = emptySet(),
    backendAvailable: Boolean = true,
    backendUnavailableMessage: String = "",
    restoredConsent: PendingConsent? = null,
    restoredAutoFailureOwner: LogDialogOwner? = null,
) {
    private val consentRecovery = ConsentRecovery(
        restoredConsent,
        enqueue = { task -> worker.execute { refreshSnapshot(); post { task.run() } } },
        resume = ::resumeConnection,
        refuse = { report("VPN permission was not granted") },
    )
    @Volatile private var backendAvailable = backendAvailable
    @Volatile private var backendUnavailableMessage = backendUnavailableMessage

    var state by mutableStateOf(ScreenState(
        source = restoredSourceEditorState?.getString(SOURCE_TEXT).orEmpty(),
        sourceDirty = restoredSourceEditorState?.getBoolean(SOURCE_DIRTY) == true,
        loadError = DiagnosticRedaction.redact(restoredSourceEditorState?.getString(SOURCE_LOAD_ERROR).orEmpty()),
        loadErrorInline = restoredSourceEditorState?.getBoolean(SOURCE_LOAD_ERROR_INLINE) == true,
        busy = restoredConsent != null,
        waitingForVpnPermission = restoredConsent?.granted == false,
    ))
        private set

    private fun errorsWith(sessionFailure: String, inline: Boolean = true) =
        // Upload errors show on the line above the logs, not in this dialog (decided 08.12).
        listOf(state.loadError.takeIf { inline || !state.loadErrorInline }.orEmpty(), state.error, sessionFailure, state.logsError).filter(String::isNotEmpty).distinct()

    val rawErrors: List<String> get() = errorsWith(state.session.failure)

    val errors: List<String> get() = errorsWith("", inline = false)

    private var autoFailure by mutableStateOf(AutoConnectFailureNotice())
    private var retainedAutoFailureOwner = restoredAutoFailureOwner

    // Only the owner of the last open dialog can carry its presentation across a Snapshot outage.
    // Send still needs an independently confirmed recipient from latest.
    val savedAutoFailureOwner: LogDialogOwner?
        get() = retainedAutoFailureOwner

    val showAutoConnectFailure: Boolean
        get() = !state.busy && state.pendingImport == null && autoFailure.open

    val autoFailureLogOwner: LogDialogOwner?
        get() = if (showAutoConnectFailure) LogDialogOwner(autoFailure.sessionId, autoFailure.activationId) else null

    val autoFailureUploadTarget: AutoFailureUploadTarget?
        get() {
            if (!showAutoConnectFailure || !backendAvailable) return null
            val digest = autoFailure.failureDigest ?: return null
            val target = AutoFailureUploadTarget(autoFailure.sessionId, autoFailure.activationId, digest)
            return target.takeIf { it.matches(latest) }
        }

    val inlineConnectionFailure: String?
        get() {
            if (state.busy || permissionTarget != null || consentRecovery.pending != null) return null
            return state.connectionError.ifEmpty {
                state.session.failure.takeIf {
                    sessionFailureVisible(state.session.state, attemptStarting = false) && !state.session.failureAcknowledged
                }.orEmpty()
            }.takeIf(String::isNotEmpty)
        }

    fun dismissAutoConnectFailure() {
        val owner = retainedAutoFailureOwner ?: return
        finishAutoConnectFailure(owner.sessionId, owner.activationId)
    }

    private fun finishAutoConnectFailure(sessionId: String, activationId: ULong?) {
        AutoConnectFailureStore.finish(activity, sessionId, activationId)
        retainedAutoFailureOwner = null
        autoFailure = AutoConnectFailureNotice()
    }

    /** Messages the user closed; they stay hidden until they clear from the snapshot or the user makes a new attempt. */
    var dismissedErrors by mutableStateOf(restoredDismissedErrors.let { dismissed ->
        val original = restoredSourceEditorState?.getString(SOURCE_LOAD_ERROR)
        if (!original.isNullOrEmpty() && original != state.loadError && original in dismissed)
            dismissed - original + state.loadError
        else dismissed
    })
        private set

    private val main = Handler(Looper.getMainLooper())
    private var inputValidationError: String? = null
    private val lifetime = CallbackLifetime { action -> main.post { action() } }
    private val closed: Boolean get() = lifetime.isClosed
    private fun post(action: () -> Unit) = lifetime.post(action)
    private var preparation: NativeVpnBridge.Preparation? = null
    /** A user-initiated cancel ends a resumed request; recreation (close) and a new preparation keep it. */
    private fun cancelPreparation(keepRecovery: Boolean = false) {
        val pending = permissionTarget != null || consentRecovery.pending != null
        if (!keepRecovery) consentRecovery.cancel()
        preparation?.cancel(); preparation = null; consentRecovery.dialogClosed()
        state = state.copy(
            waitingForVpnPermission = false,
            busy = if (!keepRecovery && pending) false else state.busy,
        )
    }
    private val worker = Executors.newSingleThreadScheduledExecutor()
    private val logWorker = Executors.newSingleThreadScheduledExecutor()
    private val uploadWorker = Executors.newSingleThreadExecutor()
    private var uploader: LogUploader? = null
    @Volatile private var visible = false
    @Volatile private var latest = SessionData()
    // The tile reads this with consentRecovery.pending under AppInUse's short lock, so it is written under it too.
    private var permissionTarget: PendingPermissionAction? = null
        set(value) = AppInUse.claim { field = value }
    private val selectionAdmission = SelectionAdmission<PendingPermissionAction>()
    private val loadWorker = Executors.newSingleThreadExecutor()
    private val sourceLoads = SubscriptionLoadCoordinator(
        schedule = { delayMillis, callback ->
            val task = Runnable(callback)
            main.postDelayed(task, delayMillis)
            ({ main.removeCallbacks(task) })
        },
        sessionReady = { !backendAvailable || latest.sessionId.isNotEmpty() },
        start = ::startSourceLoad,
        acceptedSourceNeedsReadBack = { retainedSubscription.acceptedSourceNeedsReadBack },
        invalid = {
            AppInUse.claim {
                state = state.copy(loadError = "Paste an HTTPS subscription URL with a host", loadErrorInline = true)
            }
        },
    )
    private var restoredLoad = ""
    private var acceptedSequence = 0L
    private var observedSessionId = ""
    private var observedSequence = 0L
    private var snapshotReadError: String? = null
    private var localManualRequest: SubscriptionRequest? = null
    private var renderedManual: SubscriptionRefresh.Retained.Attempt? = null
    private var renderedManualNotice: SubscriptionRefresh.Notice? = null
    private val manualObserver = Runnable {
        if (renderedManual?.let(retainedSubscription.delivery::successNoticeExpired) == true &&
            state.subscriptionNotice?.success() == true
        ) {
            state = state.copy(subscriptionNotice = null)
        }
        applyManualCompletion()
    }
    private var manualSnapshotSource = restoredSourceEditorState
        ?.takeIf { it.getBoolean(SOURCE_MANUAL_SNAPSHOT) }
        ?.getString(SOURCE_TEXT)?.trim()
    private var restoredPendingSource = restoredSourceEditorState
        ?.takeIf { it.getBoolean(SOURCE_LOAD_PENDING) && it.getString(SOURCE_LOAD_ERROR).isNullOrEmpty() }
        ?.getString(SOURCE_TEXT)
    @Volatile private var retainedLogViewState = retainedLogViewModel.frozenView
    @Volatile private var retainedLogViewValid: Boolean? = null
    @Volatile private var latestClearBoundary: Map<String, Long>? = null
    private val clipboard = activity.getSystemService(ClipboardManager::class.java)
    private val clipboardListener = ClipboardManager.OnPrimaryClipChangedListener {
        refreshClipboard()
    }

    private val diagnosticView = StructuredLogs(
        NativeVpnBridge.diagnosticPaths(activity).lineSequence().filter(String::isNotBlank).toList(),
        File(activity.filesDir, "diagnostic-view.json"),
    )


    init {
        if (retainedSubscription.delivery.inFlight()) {
            state = state.copy(loading = true, refreshingSubscription = true)
        }
        state = state.copy(subscriptionReadBackPending = retainedSubscription.delivery.awaitingReadBack() != null)
        retainedSubscription.delivery.attach(manualObserver)
        AppInUse.register(this, ::inUse)
        LogUploader.cleanupStartup(activity.applicationContext)
        clipboard.addPrimaryClipChangedListener(clipboardListener)
        if (backendAvailable) {
            worker.scheduleWithFixedDelay({
                if (visible) {
                    refreshSnapshot()
                    refreshClipboard()
                }
            }, 0, 500, TimeUnit.MILLISECONDS)
        } else {
            post {
                state = state.copy(error = backendUnavailableMessage.ifBlank { "Go backend is unavailable" }, sourceErrorSessionId = null)
            }
        }
        NativeVpnBridge.recordDiagnostic(activity, "startup.diagnostic_store_ready", "Android diagnostic store resolved")
        logWorker.scheduleWithFixedDelay({ if (visible) readLogs() }, 0, 750, TimeUnit.MILLISECONDS)
        // Validation-only work needs no backend session and must retain typing's
        // debounce/inline ownership rather than becoming an explicit import.
        restoredPendingSource?.takeUnless(::isHttpsSubscription)?.let {
            sourceChanged(it, LoadTrigger.TYPED)
        }
        consentRecovery.resumeInterrupted()
    }

    fun sourceChanged(value: String, trigger: LoadTrigger = LoadTrigger.TYPED) {
        val manualInFlight = sourceLoads.manualInFlight || retainedSubscription.delivery.inFlight()
        if (trigger == LoadTrigger.TYPED && manualInFlight && value.trim() == state.source.trim()) return
        if (trigger == LoadTrigger.SAVED_SOURCE) {
            // A passive refresh does not edit the draft. A recreated Activity
            // can read it again from Go instead of saving it as an import.
            val source = value.trim()
            selectionAdmission.sourceChanged { sourceLoads.change(source, trigger, isHttpsSubscription(source)) }
            return
        }
        if (trigger != LoadTrigger.RESTORE) clearInputValidation()
        selectionAdmission.invalidate()
        retainedSubscription.invalidateSource()
        state = state.copy(
            subscriptionNotice = null,
            confirmedManualRejection = null,
            subscriptionReadBackPending = false,
            refreshingSubscription = localManualRequest != null,
            loading = state.loading && (!state.refreshingSubscription || localManualRequest != null),
        )
        manualSnapshotSource = null
        cancelPreparation()
        restoredPendingSource = null
        if (trigger != LoadTrigger.RESTORE && trigger != LoadTrigger.TYPED) {
            dismissedErrors = emptySet()
        }
        val source = value.trim()
        val valid = isHttpsSubscription(source)
        val alreadyAccepted = trigger == LoadTrigger.TYPED && valid &&
            state.loadError.isEmpty() && !sourceLoads.inFlight &&
            sourceLoads.isAlreadyAccepted(source, latest.configured, latest.sourceUrl)
        selectionAdmission.sourceChanged { sourceLoads.change(source, trigger, valid, alreadyAccepted) }
        if (alreadyAccepted) {
            permissionTarget = null
            state = state.copy(
                source = source,
                sourceDirty = false,
                loading = false,
                loadError = "",
                loadErrorInline = false,
            )
            return
        }
        permissionTarget = null
        AppInUse.claim { state = state.copy(source = value, sourceDirty = true, loadError = "", loadErrorInline = false) }
    }

    val canRefreshSubscription: Boolean get() = backendAvailable && !state.loading && !state.busy &&
        !state.waitingForVpnPermission && permissionTarget == null && consentRecovery.pending == null &&
        state.pendingImport == null && !state.subscriptionReadBackPending &&
        state.session.sequence >= acceptedSequence &&
        state.session.refreshOwner().ready() && isHttpsSubscription(state.source.trim())

    fun refreshSubscription() {
        if (closed || !visible || !canRefreshSubscription || sourceLoads.inFlight) return
        val source = state.source.trim()
        // The displayed inventory can intentionally lag the backend while the editor is dirty.
        val owner = latest.refreshOwner()
        if (!owner.ready() || (!state.sourceDirty && state.session.refreshOwner() != owner)) return
        restoredPendingSource = null
        selectionAdmission.sourceChanged { sourceLoads.refresh(source) }
    }

    fun dismissSubscriptionNotice() {
        retainedSubscription.delivery.dismissNotice()
        state = state.copy(subscriptionNotice = null)
    }

    private fun startManualRefresh(request: SubscriptionRequest) {
        val owner = latest.refreshOwner()
        if (!retainedSubscription.start(activity.applicationContext, owner, request.source)) {
            sourceLoads.complete(request, succeeded = false) {}
            return
        }
        localManualRequest = request
        manualSnapshotSource = request.source.takeIf { state.sourceDirty }
        AppInUse.claim {
            state = state.copy(
                loading = true, refreshingSubscription = true, loadError = "", subscriptionNotice = null,
                confirmedManualRejection = null,
            )
        }
    }

    private fun applyManualCompletion(
        freshSnapshot: Boolean = false,
        clearedNotice: SubscriptionRefresh.Notice? = null,
    ) {
        val result = retainedSubscription.delivery.completion() ?: return
        if (closed) return
        state = state.copy(subscriptionReadBackPending = retainedSubscription.delivery.awaitingReadBack() != null)
        val request = localManualRequest
        if (request == null && (latest.sessionId.isEmpty() || sourceLoads.inFlight)) return
        val observed = result.snapshot()
        val editor = state.source.trim()
        val live = latest.refreshOwner()
        val observedOwner = observed?.refreshOwner()
        val rejected = result.confirmedRejectedOwner(editor, live, observedOwner, state.session.refreshOwner())
        val notice = result.noticeFor(editor, live, observedOwner, freshSnapshot)?.takeIf { state.pendingImport == null }
        val duplicate = notice == renderedManualNotice && notice != clearedNotice
        if (renderedManual === result.attempt() &&
            (notice == null || duplicate || renderedManualNotice?.success() == true)) return
        renderedManual = result.attempt()
        renderedManualNotice = notice
        localManualRequest = null
        val confirmed = observed ?: latest.takeIf { notice?.success() == true }
        val accepted = confirmed?.takeIf { notice != null && it.configured && it.sourceUrl == result.attempt().source }
        val render: (Boolean) -> Unit = { current ->
            AppInUse.claim {
                val finished = state.copy(
                    loading = false, refreshingSubscription = false,
                    confirmedManualRejection = rejected?.takeIf { current },
                )
                val displayedNotice = notice?.takeIf {
                    current && (!it.success() || retainedSubscription.presentSuccess(result.attempt()))
                }
                state = when {
                    !current || notice == null -> finished
                    accepted != null -> {
                        manualSnapshotSource = null
                        retainedSubscription.acceptedSourceObserved()
                        latest = accepted
                        acceptedSequence = maxOf(acceptedSequence, accepted.sequence)
                        finished.copy(
                            session = accepted, source = accepted.sourceUrl, sourceDirty = false,
                            subscriptionNotice = displayedNotice,
                        )
                    }
                    else -> finished.copy(subscriptionNotice = displayedNotice)
                }
            }
        }
        if (request != null) {
            sourceLoads.complete(request, succeeded = accepted != null && notice?.success() == true, completed = render)
            if (observed == null || notice == null) worker.execute { refreshSnapshot() }
        } else {
            render(true)
        }
    }

    private fun startSourceLoad(request: SubscriptionRequest) {
        if (request.manual) return startManualRefresh(request)
        if (!backendAvailable) {
            sourceLoads.complete(request) { current ->
                if (current) AppInUse.claim {
                    state = state.copy(loading = false,
                        loadError = backendUnavailableMessage.ifBlank { "Go backend is unavailable" },
                        loadErrorInline = request.trigger == LoadTrigger.TYPED)
                }
            }
            return
        }
        NativeVpnBridge.recordDiagnostic(activity, "subscription.load_started",
            "Loading subscription revision=${request.revision} source=${request.source}")
        AppInUse.claim { state = state.copy(loading = true) }
        loadWorker.execute {
            var targetSessionId: String? = null
            val outcome = runCatching {
                val envelope = NativeGoSession.snapshot("")
                val snapshotResponse = JSONObject(envelope)
                requireOK(snapshotResponse)
                val current = decodeSessionSnapshot(snapshotResponse, envelope)
                targetSessionId = current.sessionId
                val savedSource = request.trigger == LoadTrigger.SAVED_SOURCE
                if (savedSource && (current.serviceRestorePending || current.configured)) return@runCatching null
                request.confirmedSequence(current.configured, current.sourceUrl, current.sequence)?.let {
                    return@runCatching it
                }
                val raw = request.source.toByteArray(Charsets.UTF_8)
                val response = if (savedSource) {
                    NativeGoSession.configureSavedSource(current.sessionId, current.sequence, raw)
                } else {
                    NativeGoSession.configure(current.sessionId, current.sequence, raw)
                }
                val configured = JSONObject(response)
                requireOK(configured)
                val result = configured.getJSONObject("result")
                if (savedSource && result.optBoolean("deferred")) null else result.getLong("sequence")
            }
            val failure = outcome.exceptionOrNull()
            val sequence = outcome.getOrNull()
            val deferred = outcome.isSuccess && sequence == null
            val currentAtCompletion = !closed && request.revision == sourceLoads.revision
            val message = "Subscription revision=${request.revision} source=${request.source} " +
                "current=$currentAtCompletion closed=$closed succeeded=${sequence != null} deferred=$deferred"
            NativeVpnBridge.recordDiagnostic(
                activity.applicationContext, "subscription.load_completed", message, failure = failure)
            post {
                completeSourceLoad(request, targetSessionId, sequence, deferred, failure)
            }
        }
    }

    private fun completeSourceLoad(
        request: SubscriptionRequest,
        targetSessionId: String?,
        sequence: Long?,
        deferred: Boolean,
        failure: Throwable?,
    ) {
        if (sequence == null) {
            applySourceLoadReceipt(request, targetSessionId, sequence, deferred, failure)
            return
        }
        worker.execute {
            refreshSnapshotFrom("", false)
            post { applySourceLoadReceipt(request, targetSessionId, sequence, deferred, failure) }
        }
    }

    private fun applySourceLoadReceipt(
        request: SubscriptionRequest,
        targetSessionId: String?,
        sequence: Long?,
        deferred: Boolean,
        failure: Throwable?,
    ) {
        val targetCurrent = targetSessionId == null ||
            (targetSessionId == latest.sessionId && targetSessionId == state.session.sessionId)
        sourceLoads.complete(request, succeeded = targetCurrent && sequence != null) { current ->
            AppInUse.claim {
                state = state.copy(loading = false)
                if (current && deferred && targetCurrent) restoredLoad = ""
                if (current && targetCurrent && sequence != null) {
                    acceptedSequence = maxOf(acceptedSequence, sequence)
                    retainedSubscription.acceptedSourceObserved()
                }
                if (current && (!deferred || !targetCurrent)) {
                    val accepted = state.session.sourceUrl
                    val sameSource = targetCurrent && state.session.configured &&
                        accepted.isNotEmpty() && accepted == request.source
                    state = if (targetCurrent && sequence != null) {
                        state.copy(sourceDirty = false, loadError = "", loadErrorInline = false)
                    } else {
                        state.copy(
                            sourceDirty = !sameSource && request.trigger != LoadTrigger.SAVED_SOURCE,
                            loadError = subscriptionLoadError(
                                if (targetCurrent) failure?.message else "VPN session changed. Try again",
                                showingSavedProfiles = state.session.configured && !sameSource && accepted.isNotEmpty(),
                            ),
                            loadErrorInline = request.trigger == LoadTrigger.TYPED,
                        )
                    }
                }
            }
            worker.execute { refreshSnapshot() }
        }
    }

    fun retryLoad() = sourceChanged(state.source, LoadTrigger.RETRY)

    fun createLogView(context: android.content.Context): LiveLogView = LiveLogView(context).also { view ->
        restoredLogViewState?.let(view::restoreState)
        restoredLogViewState = null
    }

    fun saveLogViewState(): Bundle? = restoredLogViewState ?: runCatching {
        val view = activity.findViewById<android.view.View>(android.R.id.content)
        view?.let { content ->
            fun find(candidate: android.view.View): LiveLogView? {
                if (candidate is LiveLogView) return candidate
                if (candidate is android.view.ViewGroup) {
                    repeat(candidate.childCount) { index -> find(candidate.getChildAt(index))?.let { return it } }
                }
                return null
            }
            find(content)?.let { logView ->
                if (logView.hasStableState()) {
                    val boundary = latestClearBoundary
                    retainedLogViewModel.frozenView = if (boundary == null) null else {
                        logView.frozenState(boundary.toMap())?.takeIf {
                            diagnosticView.entriesVisibleAfterClear(it.entries, boundary)
                        }
                    }
                    retainedLogViewState = retainedLogViewModel.frozenView
                }
                logView.saveState()
            }
        }
    }.getOrNull()

    fun saveSourceEditorState(): Bundle? {
        if (!state.sourceDirty) return null
        return Bundle().apply {
            putString(SOURCE_TEXT, state.source)
            putBoolean(SOURCE_DIRTY, true)
            putString(SOURCE_LOAD_ERROR, state.loadError)
            putBoolean(SOURCE_MANUAL_SNAPSHOT, manualSnapshotSource == state.source.trim())
            putBoolean(SOURCE_LOAD_ERROR_INLINE, state.loadErrorInline)
            putBoolean(SOURCE_LOAD_PENDING,
                state.loadError.isEmpty() && !sourceLoads.manualInFlight && !retainedSubscription.delivery.inFlight() &&
                    (restoredPendingSource != null || sourceLoads.hasWork))
        }
    }

    fun restoreRetainedLogView(view: LiveLogView) {
        val retained = retainedLogViewState ?: return
        val valid = retainedLogViewValid ?: return
        if (retainedLogViewState !== retained) return
        if (valid) view.restoreFrozenState(retained) else view.resetToLatest()
        retainedLogViewState = null
        retainedLogViewValid = null
        retainedLogViewModel.frozenView = null
    }

    fun isStopTarget(index: Int?): Boolean {
        val s = state.session
        s.pendingTarget?.let { return it.digest == s.digest && if (index == null) it.mode == "AUTO_SELECT" else it.mode == "PROFILE_INDEX" && it.index == index }
        if (s.primaryAction != "STOP") return false
        if (index == null) return s.activeMode == "AUTO_SELECT" && s.activeDigest == s.digest
        return s.activeDigest == s.digest && if (s.state == "CONNECTED") s.activeProfileIndex == index else s.activeMode == "PROFILE_INDEX" && s.activeIndex == index
    }

    fun canAct(index: Int? = null): Boolean = !state.busy && permissionTarget == null &&
        (isStopTarget(index) || (!state.sourceBlocksInventory && state.session.sequence >= acceptedSequence && state.session.configured &&
            PermissionTargetFence.mayStartAfterConsent(
                PermissionTarget(state.session.sessionId, state.session.digest, state.session.generation, sourceLoads.revision),
                latest.permissionSnapshot(sourceLoads.revision, state.sourceBlocksInventory),
            )))

    val isProtectedFailure: Boolean get() = state.session.protectedFailure
    val retryActionEnabled: Boolean get() = isProtectedFailure && !state.busy && permissionTarget == null
    val stopActionEnabled: Boolean get() = !state.busy &&
        (state.session.primaryAction == "STOP" || state.session.vpnActive && state.session.primaryAction == "RETRY" ||
            state.session.hasUnacknowledgedTerminalFailure)

    fun actionTitle(index: Int? = null): String = if (isStopTarget(index)) {
        if (state.session.state == "CONNECTED" && state.session.pendingTarget == null) "Disconnect" else "Stop"
    } else if (index == null) "Auto connect" else "Connect"

    val status: String get() {
        val session = state.session
        return when {
            state.waitingForVpnPermission -> "Waiting for VPN permission"
            session.recovering -> "Reconnecting"
            state.error.isNotEmpty() -> "Error"
            session.state == "CONNECTED" -> "Connected"
            state.connectionError.isNotEmpty() -> "Error"
            session.state == "PROBING" || session.state == "PREPARING" -> "Connecting"
            session.state == "STOPPING" -> "Stopping"
            session.state == "FAILED" -> "Failed"
            else -> "Disconnected"
        }
    }

    /// The before/after public-address measurements; null while no attempt record exists.
    val publicIP: Pair<PublicIPMeasurement, PublicIPMeasurement>?
        get() = if (state.session.publicIPPresent) state.session.publicIPBefore to state.session.publicIPAfter else null

    private val connected get() = state.session.primaryAction == "STOP"

    val mainActionTitle: String get() = when {
        state.waitingForVpnPermission -> "Waiting for VPN permission…"
        isProtectedFailure -> if (state.busy) "Retrying…" else "Retry"
        !connected -> if (state.busy) "Connecting…" else "Auto connect"
        state.session.state == "CONNECTED" && state.session.pendingTarget == null -> "Disconnect"
        state.busy && state.session.state == "STOPPING" -> "Stopping…"
        else -> "Stop"
    }

    val mainActionEnabled: Boolean get() = when {
        isProtectedFailure -> retryActionEnabled
        connected -> !state.busy
        else -> canAct()
    }

    fun mainAction() = when {
        isProtectedFailure -> retry()
        connected -> stop()
        else -> connectOrDisconnect()
    }

    fun profileStatus(index: Int): ProfileStatus? {
        val session = state.session
        val status = sessionStatus()
        val target = if (status == ProfileStatus.FAILED) session.failureProfile ?: session.activeProfile else session.activeProfile
        val targetIndex = target?.index ?: session.activeProfileIndex
        val active = session.activeDigest == session.digest && (targetIndex == index ||
            targetIndex < 0 && session.activeMode == "PROFILE_INDEX" && session.activeIndex == index)
        return if (active) status else null
    }

    /** A running connection or unacknowledged failure from the previous subscription. */
    val orphanProfile: ProfileData? get() {
        val session = state.session
        val failed = sessionStatus() == ProfileStatus.FAILED
        val profile = if (failed) session.failureProfile ?: session.activeProfile else session.activeProfile
        return profile?.takeIf { (connected || failed) && session.activeDigest != session.digest }
    }

    fun orphanStatus(): ProfileStatus? = sessionStatus()

    private fun sessionStatus(): ProfileStatus? {
        val session = state.session
        return when {
            session.recovering -> ProfileStatus.RECONNECTING
            session.state == "CONNECTED" -> ProfileStatus.CONNECTED
            session.state == "PROBING" || session.state == "PREPARING" -> ProfileStatus.CONNECTING
            session.state == "STOPPING" -> ProfileStatus.STOPPING
            session.failure.isNotEmpty() && !session.failureAcknowledged -> ProfileStatus.FAILED
            else -> null
        }
    }

    fun dismissError(message: String) { dismissedErrors = dismissedErrors + message }

    fun forgetClearedErrors() {
        val before = dismissedErrors
        val sessionId = latest.sessionId
        if (sessionId.isNotEmpty()) dismissedErrors = forgetClearedDismissals(before, rawErrors)
        NativeVpnBridge.recordDiagnostic(activity, "ui.error_reconciliation",
            "session_id=$sessionId displayed_session_id=${state.session.sessionId} " +
                "raw_error_count=${rawErrors.size} dismissed_before=${before.size} " +
                "dismissed_after=${dismissedErrors.size} awaiting_snapshot=${sessionId.isEmpty()}", level = "DEBUG")
    }

    fun copyToClipboard(text: String) {
        clipboard.setPrimaryClip(android.content.ClipData.newPlainText("DobbyVPN error", text))
    }

    fun connectOrDisconnect(index: Int? = null) {
        val allowed = canAct(index)
        val displayed = state.session
        val latestSnapshot = latest
        NativeVpnBridge.recordDiagnostic(
            activity,
            "ui.connect_or_disconnect",
            "requested_index=${index ?: "auto"} allowed=$allowed stop_target=${isStopTarget(index)} " +
                "displayed_session_id=${displayed.sessionId} displayed_generation=${displayed.generation} " +
                "displayed_active_profile_index=${displayed.activeProfileIndex} " +
                "displayed_sequence=${displayed.sequence} " +
                "latest_session_id=${latestSnapshot.sessionId} latest_generation=${latestSnapshot.generation} " +
                "latest_active_profile_index=${latestSnapshot.activeProfileIndex} " +
                "latest_sequence=${latestSnapshot.sequence} busy=${state.busy} " +
                "source_dirty=${state.sourceDirty} loading=${state.loading} " +
                "permission_target_present=${permissionTarget != null} " +
                "source_revision=${sourceLoads.revision}",
        )
        if (!backendAvailable) {
            report(backendUnavailableMessage.ifBlank { "Go backend is unavailable" })
            return
        }
        if (!allowed) return
        if (isStopTarget(index)) { stop(); return }
        dismissedErrors = emptySet()
        // Submit the inventory the user saw, never an unseen backend replacement.
        // Permission preparation rechecks this identity against the backend.
        val current = state.session
        state = state.copy(busy = true, error = "", connectionError = "", sourceErrorSessionId = null)
        permissionTarget = PendingPermissionAction(
            current,
            SelectionData(
                digest = current.digest,
                mode = if (index == null) "AUTO_SELECT" else "PROFILE_INDEX",
                index = index ?: 0,
            ),
            PermissionTarget(current.sessionId, current.digest, current.generation, sourceLoads.revision),
        )
        preparePermission()
    }

    fun retry() {
        if (!backendAvailable) {
            report(backendUnavailableMessage.ifBlank { "Go backend is unavailable" })
            return
        }
        if (!retryActionEnabled) return
        val current = latest
        if (!current.protectedFailure || current.sessionId != state.session.sessionId) {
            worker.execute { refreshSnapshot(clearBusy = true) }
            return
        }
        dismissedErrors = emptySet()
        state = state.copy(busy = true, error = "", connectionError = "", sourceErrorSessionId = null)
        permissionTarget = PendingPermissionAction(
            session = current,
            selection = SelectionData(current.activeDigest, current.activeMode, current.activeIndex),
            fence = PermissionTarget(current.sessionId, current.digest, current.generation, sourceLoads.revision),
            retry = true,
        )
        preparePermission()
    }

    fun stop() {
        if (!backendAvailable) {
            report(backendUnavailableMessage.ifBlank { "Go backend is unavailable" })
            return
        }
        val current = state.session
        selectionAdmission.invalidate()
        cancelPreparation()
        permissionTarget = null
        if (state.busy || (current.primaryAction != "STOP" && !current.vpnActive &&
                !current.hasUnacknowledgedTerminalFailure)) return
        finishAutoConnectFailure(current.sessionId, current.activationId)
        val activation = current.activationId?.takeIf { it > 0uL }?.toString()
        state = state.copy(busy = true, error = "", connectionError = "", sourceErrorSessionId = null)
        worker.execute {
            runCatching { NativeVpnBridge.stopSelection(activity.applicationContext, current.sessionId, current.generation, activation) }
                .onSuccess { consumeSnapshotCommand(it, "Stop failed") }
                .onFailure { report(it.message ?: "Stop failed", it) }
        }
    }

    private fun preparePermission() {
        cancelPreparation(keepRecovery = true)
        val target = permissionTarget ?: return
        if (!selectionAdmission.register(target, target.fence.sourceRevision)) { consentRecovery.handoffComplete(); return }
        val details = "session_id=${target.session.sessionId} generation=${target.session.generation} " +
            "source_revision=${target.fence.sourceRevision} selection=${target.selection} retry=${target.retry}"
        lateinit var request: NativeVpnBridge.Preparation
        request = NativeVpnBridge.prepareForSelection(activity, details) { result ->
            if (closed || permissionTarget !== target) {
                if (result == NativeVpnBridge.PreparationResult.Ready) request.releaseStart()
                return@prepareForSelection
            }
            when (result) {
                NativeVpnBridge.PreparationResult.Ready -> {
                    continuePermission(true, request)
                    activity.offerNotificationPermissionOnce()
                }
                NativeVpnBridge.PreparationResult.PermissionRequired -> {
                    consentRecovery.handoffComplete()
                    state = state.copy(busy = true, waitingForVpnPermission = true, error = "", sourceErrorSessionId = null)
                }
                NativeVpnBridge.PreparationResult.Cancelled -> { consentRecovery.handoffComplete(); selectionAdmission.invalidate(target); preparation = null; permissionTarget = null; state = state.copy(busy = false, waitingForVpnPermission = false) }
                NativeVpnBridge.PreparationResult.PermissionDenied -> {
                    preparation = null
                    continuePermission(false)
                }
                is NativeVpnBridge.PreparationResult.Failed -> {
                    consentRecovery.handoffComplete()
                    selectionAdmission.invalidate(target)
                    preparation = null
                    permissionTarget = null
                    report("Android VPN service could not be prepared: ${result.error.message}", result.error)
                }
            }
        }
        preparation = request
    }

    /** The connection the user asked for, from the click until the start command is issued. */
    fun pendingConsent(): PendingConsent? = permissionTarget?.let { consentRecovery.save(pendingOf(it)) }
        ?: consentRecovery.pending

    private fun pendingOf(target: PendingPermissionAction) = PendingConsent(
        index = if (target.selection.mode == "PROFILE_INDEX") target.selection.index else null,
        retry = target.retry,
        sessionId = target.fence.sessionId,
        digest = target.fence.digest,
        generation = target.fence.generation,
    )

    /** Continues the connection saved by a previous Activity instance, or reports a refusal. */
    fun consentReturned(granted: Boolean) {
        state = state.copy(waitingForVpnPermission = false)
        consentRecovery.result(granted)
    }

    fun consentLaunched() {
        consentRecovery.dialogLaunched()
        state = state.copy(busy = true, waitingForVpnPermission = true, error = "", sourceErrorSessionId = null)
    }

    /**
     * The recovery state stays saved until the start command was issued (or the attempt ended),
     * so an Activity recreated while the preparation is still running resumes it again.
     */
    private fun resumeConnection(intent: PendingConsent) {
        if (closed) return
        val current = latest
        if (!intent.stillCurrent(current.sessionId, current.digest, current.generation)) {
            consentRecovery.handoffComplete()
            report("VPN connection was not started. Try again")
            return
        }
        // Release restored admission only within this synchronous transition to a new preparation.
        state = state.copy(busy = false, waitingForVpnPermission = false)
        if (intent.retry) {
            if (!retryActionEnabled) { consentRecovery.handoffComplete(); report("VPN connection was not started. Try again"); return }
            retry()
        } else {
            if (isStopTarget(intent.index)) { consentRecovery.handoffComplete(); return }
            if (!canAct(intent.index)) { consentRecovery.handoffComplete(); report("VPN connection was not started. Try again"); return }
            connectOrDisconnect(intent.index)
        }
        // No preparation was queued, so nothing will complete the handoff later.
        if (permissionTarget == null) consentRecovery.handoffComplete()
    }

    private fun continuePermission(granted: Boolean, startPreparation: NativeVpnBridge.Preparation? = null) {
        val target = permissionTarget ?: return
        state = state.copy(waitingForVpnPermission = false)
        // One step for the tile: the pending consent takes over before the permission target is cleared.
        AppInUse.claim {
            if (granted) consentRecovery.hold(pendingOf(target))
            permissionTarget = null
        }
        if (!granted) { consentRecovery.handoffComplete(); selectionAdmission.invalidate(target); report("VPN permission was not granted"); return }
        val selected = target.session
        val current = latest
        if (!target.retry && !PermissionTargetFence.stillCurrent(
                target.fence,
                current.permissionSnapshot(sourceLoads.revision, state.sourceBlocksInventory),
            )) {
            consentRecovery.handoffComplete()
            selectionAdmission.invalidate(target)
            startPreparation?.releaseStart()
            worker.execute { refreshSnapshot(clearBusy = true) }
            return
        }
        state = state.copy(busy = true, error = "", sourceErrorSessionId = null)
        val submitted = Runnable {
            var admitted = false
            val command = runCatching {
                val envelope = NativeGoSession.snapshot(selected.sessionId)
                val response = JSONObject(envelope)
                requireOK(response)
                val snapshot = decodeSessionSnapshot(response, envelope)
                val sessionId = snapshot.sessionId
                val sequence = snapshot.sequence
                val generation = snapshot.generation
                val digest = snapshot.digest
                val primaryAction = snapshot.primaryAction
                val canSwitch = snapshot.canSwitch
                val hasPendingTarget = snapshot.pendingTarget != null
                val retryStillCurrent = target.retry &&
                    sessionId == selected.sessionId &&
                    generation == selected.generation &&
                    snapshot.protectedFailure &&
                    snapshot.activeDigest == target.selection.digest &&
                    snapshot.activeMode == target.selection.mode &&
                    snapshot.activeIndex == target.selection.index
                val freshRevision = sourceLoads.revision
                val freshSnapshot = PermissionSnapshot(
                    sessionId = sessionId,
                    digest = digest,
                    generation = generation,
                    sourceRevision = freshRevision,
                    sourceDirty = freshRevision != target.fence.sourceRevision,
                    hasPendingTarget = hasPendingTarget,
                    primaryAction = primaryAction,
                    canSwitch = canSwitch,
                )
                if (target.retry && !retryStillCurrent) {
                    NativeVpnBridge.recordDiagnostic(
                        activity,
                        "ui.permission_selection_discarded",
                        "reason=retry_target_stale selection=${target.selection} " +
                            "fence=${target.fence} snapshot=$freshSnapshot",
                    )
                    null
                } else if (!target.retry && !PermissionTargetFence.mayStartAfterConsent(target.fence, freshSnapshot)) {
                    NativeVpnBridge.recordDiagnostic(
                        activity,
                        "ui.permission_selection_discarded",
                        "reason=consent_fence_rejected selection=${target.selection} " +
                            "fence=${target.fence} snapshot=$freshSnapshot",
                    )
                    null
                } else if (!selectionAdmission.claim(target, target.fence.sourceRevision)) {
                    NativeVpnBridge.recordDiagnostic(activity.applicationContext, "ui.permission_selection_discarded",
                        "reason=admission_invalidated selection=${target.selection} fence=${target.fence}")
                    null
                } else {
                    admitted = true
                    NativeVpnBridge.recordDiagnostic(activity.applicationContext, "ui.selection_admitted",
                        "session_id=$sessionId generation=$generation source_revision=${target.fence.sourceRevision} selection=${target.selection} retry=${target.retry}")
                    NativeVpnBridge.startSelection(
                        sessionId,
                        sequence,
                        target.selection.mode,
                        target.selection.index,
                        target.selection.digest,
                        !target.retry,
                        checkNotNull(startPreparation),
                        retry = target.retry,
                    )
                }
            }
            startPreparation?.releaseStart()
            post { if (preparation === startPreparation) preparation = null }
            // The start command is issued (or rejected); the backend now owns the attempt.
            consentRecovery.handoffComplete()
            if (!admitted) selectionAdmission.invalidate(target)
            if (admitted) {
                NativeVpnBridge.recordDiagnostic(activity.applicationContext, "ui.selection_completed",
                    "session_id=${target.session.sessionId} generation=${target.session.generation} source_revision=${target.fence.sourceRevision} " +
                        "selection=${target.selection} closed=$closed succeeded=${command.isSuccess}", command.exceptionOrNull())
            }
            command.onSuccess { encoded ->
                if (encoded == null) refreshSnapshot(clearBusy = true)
                else consumeSnapshotCommand(encoded, "Connect failed", connection = true)
            }
                .onFailure { reportConnectionFailure(it.message ?: "Connect failed", it) }
        }
        try {
            worker.execute(submitted)
        } catch (rejected: java.util.concurrent.RejectedExecutionException) {
            startPreparation?.releaseStart()
            consentRecovery.handoffComplete()
            selectionAdmission.invalidate(target)
            if (!closed) throw rejected
        }
    }

    /**
     * What the main button refuses to start through; the Quick Settings tile then opens the app instead.
     * The tile reads it on its own thread under [AppInUse.claim], which the app also takes to become busy.
     */
    private fun inUse(): Boolean = visible || state.loading || state.sourceDirty || state.loadError.isNotEmpty() ||
        permissionTarget != null || consentRecovery.pending != null

    fun setVisible(value: Boolean) {
        AppInUse.claim { visible = value }
        if (value) {
            worker.execute { if (visible) refreshSnapshot() }
            refreshClipboard()
        }
    }

    private fun refreshClipboard() {
        if (Looper.myLooper() != Looper.getMainLooper()) {
            post { refreshClipboard() }
            return
        }
        val available = runCatching {
            if (!clipboard.hasPrimaryClip()) false
            else clipboard.primaryClipDescription?.let { description ->
                description.hasMimeType(ClipDescription.MIMETYPE_TEXT_PLAIN) ||
                    description.hasMimeType(ClipDescription.MIMETYPE_TEXT_HTML)
            } == true
        }.getOrDefault(false)
        if (state.canPaste != available) state = state.copy(canPaste = available)
    }

    fun paste() {
        val clip = try {
            if (clipboard.hasPrimaryClip()) clipboard.primaryClip else null
        } catch (failure: Exception) {
            report("Android could not read the clipboard", failure, inputValidation = true)
            return
        }
        if (clip == null || clip.itemCount == 0) {
            report("Clipboard is empty. Copy an HTTPS subscription URL first", inputValidation = true)
            return
        }
        val value = try {
            val item = clip.getItemAt(0)
            (item.text ?: item.coerceToText(activity))?.toString()?.trim().orEmpty()
        } catch (failure: Exception) {
            report("Clipboard item could not be read. Copy an HTTPS subscription URL first", failure, inputValidation = true)
            return
        }
        if (value.isEmpty()) {
            report("Clipboard item has no text. Copy an HTTPS subscription URL first", inputValidation = true)
            return
        }
        importSubscription(value, LoadTrigger.PASTE)
    }

    private fun importSubscription(value: String, trigger: LoadTrigger) {
        if (!isHttpsSubscription(value)) {
            report("Paste an HTTPS subscription URL with a host", inputValidation = true)
            return
        }
        if (trigger != LoadTrigger.RESTORE) clearInputValidation()
        val source = value.trim()
        if (source == state.source && sourceLoads.hasOutstanding(source)) return
        val noOutstandingLoad = !sourceLoads.hasWork
        if (noOutstandingLoad && state.loadError.isEmpty() &&
            sourceLoads.isAlreadyAccepted(source, latest.configured, latest.sourceUrl)
        ) {
            state = state.copy(
                source = source, sourceDirty = false, loadError = "", loadErrorInline = false,
                error = if (trigger == LoadTrigger.RESTORE) state.error else "",
                sourceErrorSessionId = if (trigger == LoadTrigger.RESTORE) state.sourceErrorSessionId else null,
            )
            return
        }
        sourceChanged(value, trigger)
    }

    private fun isHttpsSubscription(value: String) =
        SubscriptionRefresh.validSource(value)

    fun importLink(value: String) {
        try {
            val response = JSONObject(NativeGoSession.parseImportLink(value))
            if (!response.getBoolean("ok")) {
                val failure = response.getJSONObject("error")
                throw IllegalArgumentException(failure.getString("message"))
            }
            val result = response.getJSONObject("result")
            if (result.getString("kind") == "import") {
                state = state.copy(pendingImport = result.getString("source"))
            }
        } catch (failure: LinkageError) {
            handleNativeLinkageFailure(failure, "import_parse")
        } catch (failure: Exception) { report("Use dobbyvpn://import?url= followed by an encoded HTTPS subscription URL", failure, inputValidation = true) }
    }

    fun confirmImport() {
        val source = state.pendingImport ?: return
        state = state.copy(pendingImport = null)
        importSubscription(source, LoadTrigger.IMPORT)
    }

    fun cancelImport() { state = state.copy(pendingImport = null) }

    fun restorePendingImport(source: String) { state = state.copy(pendingImport = source) }

    // Keep consumption across recompositions, including when one of two notices closes.
    var uploadAnnouncements by mutableStateOf(UploadAnnouncements())
        private set

    fun restoreUploadedReference(reference: String, owner: LogDialogOwner? = null) {
        uploadAnnouncements = UploadAnnouncements(reference)
        state = state.copy(uploadedReference = reference, uploadDialogOwner = owner)
    }

    /**
     * Android saves the activity state when it stops, but an upload keeps running in the
     * background; its result is kept here until Close, a new upload or a fresh launch.
     */
    private val uploadResult = activity.getSharedPreferences("log-upload-result", android.content.Context.MODE_PRIVATE)

    fun forgetUploadResult() { uploadResult.edit().clear().commit() }

    /** Returns false when no upload finished since the last Close, new upload or fresh launch. */
    fun restoreUploadResult(): Boolean {
        if (!uploadResult.contains("reference")) return false
        val reference = uploadResult.getString("reference", "").orEmpty()
        val error = uploadResult.getString("error", "").orEmpty()
        val errorAnnounced = uploadResult.getBoolean("error_announced", error.isNotEmpty())
        uploadAnnouncements = UploadAnnouncements(
            reference, errorAnnounced, restoredCleanupError = reference.isNotEmpty() && error.isNotEmpty(),
        )
        val owner = LogDialogOwner.restore(uploadResult.getString("owner_session", null), uploadResult.getString("owner_activation", null))
        state = state.copy(uploadedReference = reference, uploadError = error, uploadDialogOwner = owner)
        return true
    }

    fun canUseUploadNotices(owner: LogDialogOwner?): Boolean =
        if (owner == null) !showAutoConnectFailure else owner == autoFailureLogOwner && owner == state.uploadDialogOwner

    fun takeUploadAnnouncement(unobscured: Boolean, owner: LogDialogOwner? = null): String? {
        if (!canUseUploadNotices(owner)) return null
        val reference = state.uploadedReference
        val error = state.uploadError
        val announcesError = error.isNotEmpty() && !uploadAnnouncements.errorAnnounced
        val message = uploadAnnouncements.take(reference, error.isNotEmpty(), unobscured) ?: return null
        // Some errors only live in the current screen state, such as backend unavailability.
        if (announcesError && uploadResult.getString("error", null) == error &&
            uploadResult.getString("reference", null) == reference
        ) {
            uploadResult.edit().putBoolean("error_announced", true).apply()
        }
        return message
    }

    private fun finishUpload(reference: String, error: String, owner: LogDialogOwner?) {
        // A cleanup error and the confirmed reference can coexist. Closing one
        // must preserve the other across Activity recreation.
        if (reference.isEmpty() && error.isEmpty()) {
            forgetUploadResult()
            uploadAnnouncements = UploadAnnouncements()
        } else {
            uploadResult.edit().putString("reference", reference).putString("error", error)
                .putString("owner_session", owner?.sessionId).putString("owner_activation", owner?.activationId?.toString())
                .putBoolean("error_announced", error.isNotEmpty() && uploadAnnouncements.errorAnnounced).commit()
        }
        state = state.copy(uploadingLogs = false, uploadedReference = reference, uploadError = error, uploadDialogOwner = owner)
    }

    fun reportInterruptedUpload(owner: LogDialogOwner?) {
        finishUpload(state.uploadedReference, "Log upload was interrupted. Upload logs again.", owner)
    }


    private var logStamp: List<Long>? = null
    private var logStampRetained: Any? = null

    private fun readLogs() {
        val retained = retainedLogViewState
        val stamp = diagnosticView.stamp()
        if (stamp == logStamp && retained === logStampRetained) return
        val result = diagnosticView.readWithRetainedBoundary(retained?.entries, retained?.clearBoundary)
        if (result.error.isEmpty()) { logStamp = stamp; logStampRetained = retained }
        post {
            latestClearBoundary = result.clearBoundary
            if (retained != null && retainedLogViewState === retained) {
                retainedLogViewValid = result.retainedEntriesVisible == true
            }
            state = state.copy(logs = result.entries.filter { StructuredLogs.isShownOnScreen(it) }, logsError = result.error)
        }
    }

    fun clearLogs() {
        logWorker.execute {
            try {
                diagnosticView.clear()
                NativeVpnBridge.recordAppStarted(activity)
                post { state = state.copy(logs = emptyList(), clearRevision = state.clearRevision + 1) }
            } catch (failure: Exception) { post { state = state.copy(logsError = failure.stackTraceToString()) } }
        }
    }

    fun exportLogs() {
        activity.beginLogExport()
    }

    fun exportAutoFailureLogs(owner: LogDialogOwner) {
        if (owner == autoFailureLogOwner) activity.beginLogExport(owner)
    }

    fun setExportingLogs(exporting: Boolean, error: String = "", owner: LogDialogOwner? = null) {
        state = state.copy(exportingLogs = exporting, logExportError = error, exportDialogOwner = owner)
    }

    fun uploadLogs() {
        if (state.uploadingLogs) return
        if (!backendAvailable) {
            uploadAnnouncements = UploadAnnouncements(state.uploadedReference)
            state = state.copy(uploadError = backendUnavailableMessage.ifBlank { "Go backend is unavailable" }, uploadDialogOwner = null)
            return
        }
        val selected = latest
        if (!selected.logsUploadAvailable) return
        uploadLogsTo(selected.sessionId, selected.digest)
    }

    fun uploadAutoFailureLogs(target: AutoFailureUploadTarget) {
        if (state.uploadingLogs || target != autoFailureUploadTarget) return
        val owner = LogDialogOwner(target.sessionId, target.activationId)
        uploadLogsTo(target.sessionId, target.digest, owner) {
            val current = readUploadSnapshot(target.sessionId)
            check(target.matches(current)) { "The provider could not be confirmed. Share logs instead." }
        }
    }

    private fun readUploadSnapshot(sessionId: String): SessionData {
        val envelope = NativeGoSession.snapshot(sessionId)
        val response = JSONObject(envelope)
        requireOK(response)
        return decodeSessionSnapshot(response, envelope)
    }

    private fun uploadLogsTo(sessionId: String, digest: String, owner: LogDialogOwner? = null, beforePrepare: (() -> Unit)? = null) {
        val attempt = LogUploader(activity.applicationContext)
        uploader = attempt
        forgetUploadResult()
        uploadAnnouncements = UploadAnnouncements()
        state = state.copy(uploadingLogs = true, uploadError = "", uploadedReference = "", uploadDialogOwner = owner)
        uploadWorker.execute {
            val outcome = runCatching { attempt.upload(sessionId, digest, beforePrepare) }
            NativeVpnBridge.recordDiagnostic(activity.applicationContext, "logs.upload_completed",
                if (outcome.isSuccess) "Diagnostic upload completed" else "Diagnostic upload failed",
                outcome.exceptionOrNull())
            post {
                if (uploader === attempt) {
                    uploader = null
                    outcome.fold(
                        onSuccess = { finishUpload(it.reference, it.cleanupError, owner) },
                        onFailure = { finishUpload("", it.message?.takeIf(String::isNotBlank) ?: it.toString(), owner) },
                    )
                }
            }
        }
    }

    fun dismissUploadSuccess(owner: LogDialogOwner? = null) {
        if (!state.uploadingLogs && canUseUploadNotices(owner)) finishUpload("", state.uploadError, state.uploadDialogOwner)
    }

    fun dismissUploadError(owner: LogDialogOwner? = null) {
        if (!state.uploadingLogs && canUseUploadNotices(owner)) finishUpload(state.uploadedReference, "", state.uploadDialogOwner)
    }

    fun copyUploadText(text: String): Boolean {
        // setPrimaryClip can be silently refused. Verify this write using only
        // description metadata, never read the user's clipboard contents.
        val key = "com.dobby.upload.copy"
        val token = java.util.UUID.randomUUID().toString()
        val clip = ClipData.newPlainText("DobbyVPN logs", text)
        clip.description.extras = android.os.PersistableBundle().apply { putString(key, token) }
        return try {
            clipboard.setPrimaryClip(clip)
            clipboard.primaryClipDescription?.extras?.getString(key) == token
        } catch (_: RuntimeException) {
            false
        }
    }

    fun close() {
        retainedSubscription.delivery.detach(manualObserver)
        AppInUse.unregister(this)
        selectionAdmission.close {
            lifetime.close()
            sourceLoads.close()
        }
        cancelPreparation(keepRecovery = true)
        permissionTarget = null
        clipboard.removePrimaryClipChangedListener(clipboardListener)
        uploader?.cancel()
        uploadWorker.shutdownNow()
        worker.shutdownNow()
        logWorker.shutdownNow()
        loadWorker.shutdownNow()
    }

    private fun refreshSnapshot(clearBusy: Boolean = false) = refreshSnapshotFrom(latest.sessionId, clearBusy)

    private fun refreshSnapshotFrom(sessionId: String, clearBusy: Boolean) {
        if (closed) return
        if (!backendAvailable) {
            if (clearBusy) post { state = state.copy(busy = false) }
            return
        }
        try {
            val manualRead = retainedSubscription.delivery.awaitingReadBack()
            var reattached = false
            var envelope = NativeGoSession.snapshot(sessionId)
            var response = JSONObject(envelope)
            val failureCode = response.optJSONObject("error")?.optString("code").orEmpty()
            if (!response.optBoolean("ok") && sessionId.isNotEmpty() && failureCode == "NOT_FOUND") {
                reattached = true
                envelope = NativeGoSession.snapshot("")
                response = JSONObject(envelope)
            }
            requireOK(response)
            val current = decodeSessionSnapshot(response, envelope)
            // Command policy consumes only the backend snapshot. The UI projection
            // below preserves inventory while a source edit is still pending.
            post { applyObservedSnapshot(current, reattached, clearBusy, manualRead) }
        } catch (failure: LinkageError) {
            handleNativeLinkageFailure(failure)
        } catch (failure: Exception) {
            val message = commandError(failure)
            NativeVpnBridge.recordDiagnostic(activity, "ui.snapshot_failed", message, failure)
            post {
                latest = SessionData()
                snapshotReadError = message
                autoFailure = retainedAutoFailureOwner?.let { AutoConnectFailureStore.openFor(activity, it) }
                    ?: AutoConnectFailureNotice()
                if (!autoFailure.open) retainedAutoFailureOwner = null
                state = state.copy(session = SessionData(), busy = false, error = message, sourceErrorSessionId = null)
            }
        }
    }

    internal fun applyObservedSnapshot(
        current: SessionData,
        reattached: Boolean = false,
        clearBusy: Boolean = false,
        manualRead: SubscriptionRefresh.Retained.Attempt? = retainedSubscription.delivery.awaitingReadBack(),
    ) {
        val sameObservation = current.sessionId == observedSessionId
        val sameDisplaySession = current.sessionId == state.session.sessionId
        val minimumSequence = maxOf(
            if (sameObservation) observedSequence else 0L,
            if (sameDisplaySession) state.session.sequence else 0L,
            if (sameObservation || sameDisplaySession) acceptedSequence else 0L,
        )
        if (current.sequence < minimumSequence) return
        if (!sameObservation && !sameDisplaySession) acceptedSequence = 0
        observedSessionId = current.sessionId
        observedSequence = current.sequence
        val noticeObserved = current.savedProfilesVisible ||
            (latest.savedProfilesVisible && latest.sessionId == current.sessionId &&
                latest.sequence == current.sequence && latest.sourceUrl == current.sourceUrl &&
                latest.digest == current.digest && latest.offlineAcceptedAt == current.offlineAcceptedAt &&
                current.offlineAcceptedAt.isNotEmpty())
        latest = current.copy(savedProfilesVisible = noticeObserved)
        autoFailure = AutoConnectFailureStore.observe(activity, current)
            .takeIf { it.matches(current.sessionId, current.activationId) } ?: AutoConnectFailureNotice()
        retainedAutoFailureOwner = if (autoFailure.open) LogDialogOwner(autoFailure.sessionId, autoFailure.activationId) else null
        val recoveredSnapshotError = snapshotReadError
        snapshotReadError = null
        sourceLoads.snapshotObserved()
        val reconciledManual = !sourceLoads.inFlight && SubscriptionRefresh.confirmsEditorSource(
            manualSnapshotSource, state.source.trim(), current.refreshOwner(),
        )
        if (reconciledManual) {
            manualSnapshotSource = null
            retainedSubscription.acceptedSourceObserved()
            acceptedSequence = current.sequence
        }
        val sourceDirty = state.sourceDirty && !reconciledManual
        val displayedSession = if (sourceDirty && current.sessionId == state.session.sessionId) {
            val sameInventory = current.sourceUrl == state.session.sourceUrl && current.digest == state.session.digest
            current.copy(
                configured = state.session.configured,
                sourceUrl = state.session.sourceUrl,
                offlineAcceptedAt = if (sameInventory) current.offlineAcceptedAt else state.session.offlineAcceptedAt,
                savedProfilesVisible = sameInventory && noticeObserved,
                digest = state.session.digest,
                profiles = state.session.profiles,
            )
        } else {
            latest
        }
        val pendingRead = retainedSubscription.delivery.awaitingReadBack()
        retainedSubscription.delivery.readBack(manualRead, current.refreshOwner())
        val previousNotice = state.subscriptionNotice
        state = state.copy(
            session = displayedSession,
            connectionError = state.connectionError.takeIf {
                // A rejected Switch leaves the previous connection and its generation intact.
                current.sessionId == state.session.sessionId && current.activationId == state.session.activationId &&
                    current.generation == state.session.generation && current.state == state.session.state
            }.orEmpty(),
            confirmedManualRejection = state.confirmedManualRejection?.takeIf {
                it.stillAcceptedBy(current.refreshOwner())
            },
            subscriptionReadBackPending = retainedSubscription.delivery.awaitingReadBack() != null,
            subscriptionNotice = state.subscriptionNotice?.takeIf {
                current.sessionId == state.session.sessionId && current.digest == state.session.digest &&
                    current.sourceUrl == state.session.sourceUrl && current.refreshOwner().ready()
            },
            source = if (sourceDirty || current.sourceUrl.isEmpty()) state.source else current.sourceUrl,
            sourceDirty = sourceDirty,
            error = when {
                current.sourceError.isNotEmpty() -> current.sourceError
                state.error == recoveredSnapshotError -> ""
                reattached || (state.session.sessionId.isNotEmpty() && current.sessionId != state.session.sessionId) ||
                    (state.sourceErrorSessionId != null && state.sourceErrorSessionId != current.sessionId) -> ""
                else -> state.error
            },
            sourceErrorSessionId = when {
                current.sourceError.isNotEmpty() -> current.sessionId
                !reattached && state.sourceErrorSessionId == current.sessionId -> state.sourceErrorSessionId
                else -> null
            },
            busy = if (clearBusy) false else state.busy,
        )
        applyManualCompletion(
            freshSnapshot = pendingRead == null || manualRead === pendingRead,
            // A matching retained warning may still apply to the inventory
            // that just replaced the one on which it was first shown.
            clearedNotice = previousNotice?.takeIf { state.subscriptionNotice == null },
        )
        restoredPendingSource?.takeIf { current.sessionId.isNotEmpty() }?.let { source ->
            restoredPendingSource = null
            importSubscription(source, LoadTrigger.RESTORE)
        }
        val restoreKey = current.sessionId + "|" + state.source
        if (!current.serviceRestorePending && !current.configured && !state.sourceDirty &&
            state.source.isNotEmpty() && restoredLoad != restoreKey) {
            restoredLoad = restoreKey
            sourceChanged(state.source, LoadTrigger.SAVED_SOURCE)
        }
        sourceLoads.sessionBecameReady()
    }

    internal fun handleNativeLinkageFailure(failure: LinkageError, operation: String = "snapshot") {
        val message = failure.message?.takeIf(String::isNotBlank) ?: "Go backend is unavailable"
        NativeVpnBridge.recordNativeFailure(activity.applicationContext, "go.${operation}_linkage_failed", failure)
        if (closed) return
        post {
            backendUnavailableMessage = message
            backendAvailable = false
            latest = SessionData()
            retainedAutoFailureOwner = null
            autoFailure = AutoConnectFailureNotice()
            state = state.copy(session = SessionData(), busy = false, error = message, sourceErrorSessionId = null)
        }
    }

    private fun consumeSnapshotCommand(encoded: String, fallback: String, connection: Boolean = false) {
        try {
            val response = JSONObject(encoded)
            requireOK(response)
            response.getJSONObject("result")
            refreshSnapshot(clearBusy = true)
        } catch (failure: Exception) {
            if (connection) reportConnectionFailure(commandError(failure, fallback), failure)
            else report(commandError(failure, fallback), failure)
        }
    }

    private fun reportConnectionFailure(message: String, failure: Throwable) {
        NativeVpnBridge.recordDiagnostic(activity, "ui.failure", message, failure)
        post { state = state.copy(busy = false, waitingForVpnPermission = false, connectionError = message) }
    }

    private fun requireOK(response: JSONObject) {
        if (response.optBoolean("ok")) return
        val failure = response.optJSONObject("error")
        val message = failure?.optString("message").orEmpty()
        val code = failure?.optString("code").orEmpty()
        throw IllegalStateException(if (code.isEmpty()) message.ifEmpty { "Go backend command failed" } else "$message ($code)")
    }

    private fun commandError(failure: Exception, fallback: String = "Go backend command failed"): String =
        failure.message?.takeIf(String::isNotBlank) ?: fallback

    private fun clearInputValidation() {
        val message = inputValidationError ?: return
        inputValidationError = null
        if (state.error == message && state.sourceErrorSessionId == null) {
            state = state.copy(error = "")
        }
    }

    private fun report(message: String, failure: Throwable? = null, inputValidation: Boolean = false) {
        NativeVpnBridge.recordDiagnostic(activity, "ui.failure", message, failure)
        post {
            inputValidationError = message.takeIf { inputValidation }
            dismissedErrors = dismissedErrors - message
            state = state.copy(busy = false, waitingForVpnPermission = false, error = message, sourceErrorSessionId = null)
        }
    }
}

private val scrollThumbPaint = android.graphics.Paint(android.graphics.Paint.ANTI_ALIAS_FLAG).apply {
    color = 0x8055504A.toInt()
}

internal fun android.graphics.Canvas.drawScrollThumb(
    density: Float, width: Float, height: Float, contentHeight: Int, offset: Int, originY: Float = 0f,
) {
    val inset = 9f * density
    val track = height - 2 * inset
    if (contentHeight <= height || contentHeight == Int.MAX_VALUE || track <= 0f) return
    val length = (track * height / contentHeight).coerceIn(minOf(24f * density, track), track)
    val top = originY + inset + (track - length) * (offset / (contentHeight - height)).coerceIn(0f, 1f)
    val center = width - 4f * density
    val radius = 1.25f * density
    drawRoundRect(center - radius, top, center + radius, top + length, radius, radius, scrollThumbPaint)
}

internal class LogHighlightSpan(
    val highlight: LogHighlight,
    val label: String,
    val color: Int,
    content: android.widget.TextView,
) : android.text.style.LeadingMarginSpan {
    private val dotGap = content.paint.textSize * 0.35f
    private val trailingGap = content.paint.textSize * 0.45f
    private val dotRadius = content.paint.textSize * 0.22f
    private val labelWidth: Float

    init {
        val measure = android.graphics.Paint(content.paint).apply {
            typeface = content.typeface
            textSize = content.textSize
        }
        labelWidth = measure.measureText(label)
    }

    private val marginWidth = kotlin.math.ceil(dotRadius * 2f + dotGap + labelWidth + trailingGap).toInt().coerceAtLeast(1)

    override fun getLeadingMargin(first: Boolean): Int = if (first) marginWidth else 0

    override fun drawLeadingMargin(
        canvas: android.graphics.Canvas,
        paint: android.graphics.Paint,
        x: Int,
        dir: Int,
        top: Int,
        baseline: Int,
        bottom: Int,
        text: CharSequence,
        start: Int,
        end: Int,
        first: Boolean,
        layout: android.text.Layout,
    ) {
        if (!first) return
        val left = if (dir == android.text.Layout.DIR_RIGHT_TO_LEFT) x - marginWidth else x
        val savedColor = paint.color
        val savedStyle = paint.style
        val savedTextAlign = paint.textAlign
        val savedTypeface = paint.typeface
        try {
            paint.color = color
            paint.style = android.graphics.Paint.Style.FILL
            paint.textAlign = android.graphics.Paint.Align.LEFT
            paint.typeface = android.graphics.Typeface.MONOSPACE
            val centerY = baseline + (paint.fontMetrics.ascent + paint.fontMetrics.descent) / 2f
            canvas.drawCircle(left + dotRadius, centerY, dotRadius, paint)
            canvas.drawText(label, left + dotRadius * 2f + dotGap, baseline.toFloat(), paint)
        } finally {
            paint.color = savedColor
            paint.style = savedStyle
            paint.textAlign = savedTextAlign
            paint.typeface = savedTypeface
        }
    }
}

internal class LiveLogView(context: android.content.Context) : android.widget.ScrollView(context) {
    private val content = android.widget.TextView(context).apply {
        id = R.id.logs_content
        typeface = android.graphics.Typeface.MONOSPACE
        textSize = 11.5f
        setLineSpacing(0f, 1.25f)
        setTextIsSelectable(true)
        contentDescription = "Connection logs"
    }
    var onDoubleTap: (x: Int, y: Int) -> Unit = { _, _ -> }
    private val gestures = android.view.GestureDetector(context, object : android.view.GestureDetector.SimpleOnGestureListener() {
        override fun onDoubleTap(event: android.view.MotionEvent): Boolean {
            onDoubleTap(event.x.toInt(), event.y.toInt())
            return true
        }
    })
    private val followState = LogFollowState()
    private val following get() = followState.followsLatest
    private var updating = false
    private var userScrolling = false
    private var lastClear = 0
    private val timeFormat = java.time.format.DateTimeFormatter.ofPattern("HH:mm:ss")
    private var rendered = emptyList<LogEntry>()
    private var latest = emptyList<LogEntry>()
    private var hasRendered = false
    private var hadScrollRange = false
    private var awaitingRestoredEntries = false
    private var restoredScrollY: Int? = null
    private var restoredVisibleBoundaries: Map<String, Long>? = null

    init {
        id = R.id.logs_viewport
        isFillViewport = true
        addView(content)
        content.setTextColor(Ink.toArgb())
        // New text is laid out after render() returns; keep the newest line in view.
        content.addOnLayoutChangeListener { _, _, _, _, bottom, _, _, _, oldBottom ->
            if (following && bottom != oldBottom) scrollToLatest()
        }
    }

    // A notice, the keyboard or the footer can resize just the viewport.
    // The TextView may keep its height and receive no layout-change callback.
    override fun onLayout(changed: Boolean, left: Int, top: Int, right: Int, bottom: Int) {
        val wasFollowing = following
        val wasUpdating = updating
        updating = true
        try {
            super.onLayout(changed, left, top, right, bottom)
            val viewportHeight = height - paddingTop - paddingBottom
            val hasScrollRange = viewportHeight > 0 && content.height > viewportHeight
            if (wasFollowing && changed) scrollToLatest()
            if (changed && viewportHeight > 0 && hasStableState() &&
                followState.viewportResized(hadScrollRange, hasScrollRange) && latest != rendered
            ) {
                // Publish the held rows after layout; a new reading gesture can pause again.
                post { if (following && latest != rendered) render(latest) }
            }
            hadScrollRange = hasScrollRange
        } finally {
            updating = wasUpdating
        }
    }

    private var consumingDoubleTap = false
    private var scrollingToLatest = false

    private fun scrollToLatest() {
        scrollingToLatest = true
        scrollTo(0, content.bottom)
        scrollingToLatest = false
    }

    // A long press selects text; the second tap of a double tap opens the menu
    // and never reaches the text, so it does not select a word.
    override fun dispatchTouchEvent(event: android.view.MotionEvent): Boolean {
        if (gestures.onTouchEvent(event) && event.actionMasked == android.view.MotionEvent.ACTION_DOWN) {
            consumingDoubleTap = true
        }
        if (!consumingDoubleTap) return super.dispatchTouchEvent(event)
        if (event.actionMasked == android.view.MotionEvent.ACTION_UP ||
            event.actionMasked == android.view.MotionEvent.ACTION_CANCEL) consumingDoubleTap = false
        return true
    }

    fun restoreState(state: Bundle) {
        followState.restore(state.getBoolean("following", true))
        restoredScrollY = state.getInt("scroll_y", 0).coerceAtLeast(0)
        awaitingRestoredEntries = !following
        val identities = state.getStringArrayList("visible_stream_ids").orEmpty()
        val offsets = state.getLongArray("visible_stream_offsets")
        restoredVisibleBoundaries = if (offsets != null && offsets.size == identities.size) {
            identities.indices.associate { identities[it] to offsets[it] }
        } else null
    }

    fun saveState(): Bundle = Bundle().apply {
        putBoolean("following", following)
        putInt("scroll_y", scrollY)
        val visibleBoundaries = rendered.mapNotNull { entry ->
            val separator = entry.id.lastIndexOf(':')
            val offset = entry.id.substring(separator + 1).toLongOrNull()
            if (separator < 0 || offset == null) null else entry.id.substring(0, separator) to offset
        }.groupBy({ it.first }, { it.second }).mapValues { (_, offsets) -> offsets.maxOrNull() ?: 0L }
        putStringArrayList("visible_stream_ids", ArrayList(visibleBoundaries.keys))
        putLongArray("visible_stream_offsets", visibleBoundaries.values.toLongArray())
    }

    fun hasStableState(): Boolean = hasRendered && !awaitingRestoredEntries

    fun frozenState(clearBoundary: Map<String, Long>): FrozenLogViewState? = if (following) null else {
        FrozenLogViewState(rendered.toList(), scrollY, clearBoundary.toMap())
    }

    fun restoreFrozenState(state: FrozenLogViewState) {
        followState.pause()
        restoredScrollY = state.scrollY.coerceAtLeast(0)
        awaitingRestoredEntries = false
        restoredVisibleBoundaries = null
        hasRendered = true
        render(state.entries)
    }

    fun resetToLatest() {
        followState.resume()
        restoredScrollY = null
        awaitingRestoredEntries = false
        restoredVisibleBoundaries = null
        render(latest)
    }

    override fun onInterceptTouchEvent(event: android.view.MotionEvent): Boolean {
        if (event.actionMasked == android.view.MotionEvent.ACTION_DOWN) userScrolling = true
        return super.onInterceptTouchEvent(event)
    }

    // Selectable text asks to keep its cursor in view after every update; while
    // following, the newest line must stay in view instead.
    override fun requestChildRectangleOnScreen(child: android.view.View, rectangle: android.graphics.Rect, immediate: Boolean): Boolean =
        if (following) false else super.requestChildRectangleOnScreen(child, rectangle, immediate)

    override fun onDrawForeground(canvas: android.graphics.Canvas) {
        super.onDrawForeground(canvas)
        canvas.drawScrollThumb(resources.displayMetrics.density, width.toFloat(), height.toFloat(),
            content.height, scrollY, scrollY.toFloat())
    }

    override fun onScrollChanged(left: Int, top: Int, oldLeft: Int, oldTop: Int) {
        super.onScrollChanged(left, top, oldLeft, oldTop)
        if (updating || scrollingToLatest || !userScrolling || top == oldTop) return
        if (followState.scrolled(canScrollVertically(1)) && latest != rendered) post { render(latest) }
    }

    fun update(entries: List<LogEntry>, clear: Int) {
        if (clear != lastClear) {
            followState.resume()
            lastClear = clear
            awaitingRestoredEntries = false
            restoredVisibleBoundaries = null
        }
        if (awaitingRestoredEntries && entries.isEmpty()) return
        if (awaitingRestoredEntries) {
            val boundaries = restoredVisibleBoundaries
            val visible = if (boundaries == null) entries else entries.filter { entry ->
                val separator = entry.id.lastIndexOf(':')
                val offset = entry.id.substring(separator + 1).toLongOrNull()
                if (separator < 0 || offset == null) false
                else boundaries[entry.id.substring(0, separator)]?.let { offset <= it } == true
            }
            awaitingRestoredEntries = false
            restoredVisibleBoundaries = null
            latest = entries
            render(visible)
            return
        }
        awaitingRestoredEntries = false
        latest = entries
        if (!hasRendered || following && rendered != entries) render(entries)
    }

    private fun render(entries: List<LogEntry>) {
        updating = true
        rendered = entries
        val text = android.text.SpannableStringBuilder()
        val muted = Muted.toArgb()
        val highlightRanges = IntArray(entries.size * 2) { -1 }
        entries.forEachIndexed { index, entry ->
            // Separate records without allocating an empty line after the last.
            if (index > 0) text.append("\n")
            val recordStart = text.length
            val time = entry.time?.atZone(java.time.ZoneId.systemDefault())?.format(timeFormat) ?: entry.timestamp
            if (time.isNotEmpty()) {
                text.append(time, android.text.style.ForegroundColorSpan(muted), android.text.Spanned.SPAN_EXCLUSIVE_EXCLUSIVE).append("  ")
            }
            val start = text.length
            text.append(entry.message)
            when (entry.level) {
                "ERROR", "FATAL", "PANIC", "WARN", "WARNING" -> android.text.style.StyleSpan(android.graphics.Typeface.BOLD)
                "DEBUG", "TRACE" -> android.text.style.ForegroundColorSpan(muted)
                else -> null
            }?.let { text.setSpan(it, start, text.length, android.text.Spanned.SPAN_EXCLUSIVE_EXCLUSIVE) }
            val highlight = entry.highlight ?: logHighlightForLevel(entry.level)
            if (highlight != LogHighlight.NEUTRAL && entry.message.isNotEmpty()) {
                val firstNewline = entry.message.indexOf('\n')
                highlightRanges[index * 2] = recordStart
                highlightRanges[index * 2 + 1] = when {
                    firstNewline >= 0 -> start + firstNewline + 1
                    index < entries.lastIndex -> text.length + 1
                    else -> text.length
                }
            }
        }
        // Paragraph spans ending at a growing builder's end expand over later
        // appends, so apply them only after every record's text is complete.
        entries.forEachIndexed { index, entry ->
            val recordStart = highlightRanges[index * 2]
            if (recordStart < 0) return@forEachIndexed
            val highlight = entry.highlight ?: logHighlightForLevel(entry.level)
            val label = when (highlight) {
                LogHighlight.CONNECTED -> "Connected"
                LogHighlight.WARNING -> "Warning"
                LogHighlight.ERROR -> "Error"
                LogHighlight.NEUTRAL -> ""
            }
            val color = when (highlight) {
                LogHighlight.CONNECTED -> LogConnected.toArgb()
                LogHighlight.WARNING -> LogWarning.toArgb()
                LogHighlight.ERROR -> LogError.toArgb()
                LogHighlight.NEUTRAL -> Muted.toArgb()
            }
            text.setSpan(
                LogHighlightSpan(highlight, label, color, content),
                recordStart, highlightRanges[index * 2 + 1], android.text.Spanned.SPAN_PARAGRAPH,
            )
        }
        val offset = restoredScrollY ?: scrollY
        restoredScrollY = null
        content.text = text
        post {
            if (following) scrollToLatest() else scrollTo(0, offset)
            hasRendered = true
            updating = false
        }
    }
}
