package com.dobby.nativebridge

import android.content.Context
import java.io.File
import java.io.IOException
import java.net.HttpURLConnection
import java.net.URL
import java.util.UUID
import java.util.concurrent.CancellationException
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import javax.net.ssl.HttpsURLConnection
import org.json.JSONObject

/** One user-owned transfer; no redirects, retries, or provider lookup after preparation. */
internal data class LogUploadResult(val reference: String, val cleanupIssue: UploadIssue? = null)

internal class LogUploader(
    private val context: Context,
    /** Called once the archive is ready and the transfer begins (tests observe this moment). */
    private val transferStarted: () -> Unit = {},
    private val responseObserved: (Int) -> Unit = {},
    /** Test-only override; production uses the fenced preparation's duration. */
    private val transferTimeoutMillis: Long? = null,
) {
    companion object {
        private var startupCleaned = false
        @Synchronized fun cleanupStartup(context: Context) {
            if (startupCleaned) return
            val dir = File(context.cacheDir, "log-uploads")
            dir.listFiles()?.forEach { file ->
                val id = file.name.removeSuffix(".gz")
                if (file.name.endsWith(".gz") && runCatching { UUID.fromString(id).toString() == id }.getOrDefault(false)) {
                    removeUploadArchive(file) { issue -> NativeVpnBridge.recordUploadDiagnostic(context, "logs.upload_cleanup_failed", issue) }
                }
            }
            startupCleaned = true
        }
    }
    private val cancelled = AtomicBoolean(false)
    @Volatile private var connection: HttpsURLConnection? = null
    fun cancel() {
        if (!cancelled.compareAndSet(false, true)) return
        val active = connection
        if (active != null) Thread({ active.disconnect() }, "dobby-log-upload-cancel").start()
    }
    private fun checkCancelled() {
        if (cancelled.get()) throw CancellationException()
    }

    fun upload(sessionId: String, digest: String, beforePrepare: (() -> Unit)? = null): LogUploadResult {
        var ownedArchive: File? = null
        var stage = UploadStage.ARCHIVE
        val timedOut = AtomicBoolean(false)
        val confirmed: String
        val cleanupIssue: UploadIssue?
        try {
            checkCancelled()
            val dir = File(context.cacheDir, "log-uploads")
            if (!dir.exists() && !dir.mkdirs()) throw IOException("Cannot create upload directory")
            // The local name only identifies the archive for cleanup.
            val archive = File(dir, "${UUID.randomUUID()}.gz")
            if (!archive.createNewFile()) throw IOException("Upload archive already exists")
            ownedArchive = archive
            // Preparation follows archive creation so the accepted size is the
            // exact bytes. A failed flush aborts before capture.
            val flushFailure = NativeGoSession.flushDiagnostics()
            if (!flushFailure.isNullOrEmpty()) throw IOException(flushFailure)
            val header = diagnosticExportHeader(
                com.dobby.vpn.BuildConfig.VERSION_NAME,
                com.dobby.vpn.BuildConfig.PROJECT_REPOSITORY_COMMIT,
                NativeVpnBridge.nativeDiagnosticsUnavailable(),
            )
            val paths = NativeVpnBridge.diagnosticPaths(context).lineSequence().filter(String::isNotBlank).map(::File).toList()
            archive.outputStream().use { writeDiagnosticArchive(it, paths, header, ::checkCancelled, requireComplete = true) }
            checkCancelled()
            stage = UploadStage.PREPARE
            if (beforePrepare != null) {
                beforePrepare()
                checkCancelled()
            }
            val response = JSONObject(NativeGoSession.prepareLogUpload(sessionId, digest, archive.length()))
            if (!response.optBoolean("ok")) {
                val error = response.optJSONObject("error")
                throw UploadFailure(UploadIssue.refusal(error?.optString("code").orEmpty(), error?.optString("message").orEmpty()))
            }
            val prepared = response.getJSONObject("result")
            val reference = prepared.getString("reference")
            val uuid = UUID.fromString(reference)
            require(uuid.version() == 7 && uuid.toString() == reference)
            val destination = prepared.getString("destination")
            val authorization = prepared.getString("authorization")
            val timeoutSeconds = prepared.getLong("timeout_seconds")
            if (timeoutSeconds <= 0) throw IOException("Upload preparation returned an invalid transfer duration")
            val transferMillis = transferTimeoutMillis ?: TimeUnit.SECONDS.toMillis(timeoutSeconds)
            stage = UploadStage.TRANSFER
            transferStarted()
            val http = URL(destination).openConnection() as? HttpsURLConnection ?: throw IOException("Upload destination is not HTTPS")
            connection = http
            val timer = Executors.newSingleThreadScheduledExecutor()
            val deadline = timer.schedule({
                timedOut.set(true)
                cancel()
            }, transferMillis, TimeUnit.MILLISECONDS)
            try {
                checkCancelled()
                http.connectTimeout = transferMillis.coerceAtMost(Int.MAX_VALUE.toLong()).toInt()
                http.readTimeout = transferMillis.coerceAtMost(Int.MAX_VALUE.toLong()).toInt()
                http.instanceFollowRedirects = false
                http.requestMethod = "PUT"
                http.doOutput = true
                http.setFixedLengthStreamingMode(archive.length())
                http.setRequestProperty("Content-Type", "application/gzip")
                http.setRequestProperty("If-None-Match", "*")
                if (authorization.isNotEmpty()) http.setRequestProperty("Authorization", authorization)
                archive.inputStream().use { input -> http.outputStream.use { output ->
                    val buffer = ByteArray(65536)
                    while (true) { checkCancelled(); val count = input.read(buffer); if (count < 0) break; output.write(buffer, 0, count) }
                } }
                checkCancelled()
                val status = http.responseCode
                responseObserved(status)
                if (status != HttpURLConnection.HTTP_CREATED) throw UploadFailure(UploadIssue.http(status))
                confirmed = reference
            } finally { deadline.cancel(false); timer.shutdownNow(); connection = null; http.disconnect() }
        } catch (failure: Exception) {
            val issue = when {
                failure is UploadFailure -> failure.issue
                timedOut.get() -> UploadIssue.from(UploadStage.TRANSFER, failure, UploadReason.TIMEOUT)
                cancelled.get() -> UploadIssue.from(stage, failure, UploadReason.CANCELED)
                else -> UploadIssue.from(stage, failure)
            }
            throw UploadFailure(issue, failure)
        } finally {
            cleanupIssue = ownedArchive?.let { archive ->
                removeUploadArchive(archive) { issue ->
                    NativeVpnBridge.recordUploadDiagnostic(context, "logs.upload_cleanup_failed", issue)
                }
            }
        }
        // A failed local cleanup cannot retract a confirmed 201.
        return LogUploadResult(confirmed, cleanupIssue)
    }
}

internal fun removeUploadArchive(archive: File, report: (UploadIssue) -> Unit): UploadIssue? {
    val issue = try {
        if (archive.exists() && !archive.delete()) UploadIssue(UploadStage.CLEANUP) else return null
    } catch (failure: Exception) {
        UploadIssue.from(UploadStage.CLEANUP, failure)
    }
    report(issue)
    return issue
}
