package com.dobby.nativebridge

import android.system.ErrnoException
import android.system.OsConstants
import java.io.EOFException
import java.io.InterruptedIOException
import java.net.ConnectException
import java.net.NoRouteToHostException
import java.net.SocketException
import java.net.UnknownHostException
import java.net.SocketTimeoutException
import java.nio.file.AccessDeniedException
import java.util.concurrent.CancellationException
import javax.net.ssl.SSLException

internal enum class UploadStage { ARCHIVE, PREPARE, TRANSFER, CLEANUP, DIAGNOSTICS }

internal enum class UploadReason {
    DNS, CONNECT, REFUSED, RESET, UNREACHABLE, SOCKET, EOF, DISK_FULL, READ_ONLY, IO, NOT_CONFIGURED,
    FAILED, CANCELED, TIMEOUT, TLS, HTTP_STATUS, PERMISSION,
    BACKEND_UNAVAILABLE, CONFLICT, TOO_LARGE, INVALID_ARCHIVE, INTERRUPTED,
}

/** A diagnostic projection. Its fields can be logged, shown, and persisted. */
internal data class UploadIssue(
    val stage: UploadStage,
    val reason: UploadReason = UploadReason.FAILED,
    val httpStatus: Int? = null,
) {
    // Transient diagnostics are not notice identity or persisted UI state.
    var diagnosticCause: String? = null
        private set

    val message: String get() = when (reason) {
        UploadReason.DNS -> "DNS lookup for the log upload server failed."
        UploadReason.CONNECT -> "Could not connect to the log upload server."
        UploadReason.REFUSED -> "The log upload server refused the connection."
        UploadReason.RESET -> "The log upload connection was reset."
        UploadReason.UNREACHABLE -> "The log upload server is unreachable."
        UploadReason.SOCKET -> "The log upload connection failed."
        UploadReason.EOF -> "The log upload stream ended unexpectedly."
        UploadReason.DISK_FULL -> "Not enough disk space for log upload."
        UploadReason.READ_ONLY -> "The file system is read-only."
        UploadReason.IO -> "An I/O error occurred during log upload."
        UploadReason.NOT_CONFIGURED -> "The VPN service has not loaded the configuration yet. Try again later."
        UploadReason.CANCELED -> "Log upload cancelled"
        UploadReason.TIMEOUT -> "Log upload timed out. Try again, or share logs."
        UploadReason.TLS -> "Could not establish a secure connection to send logs. Share logs instead."
        UploadReason.HTTP_STATUS -> "Log upload returned HTTP $httpStatus"
        UploadReason.PERMISSION -> when (stage) {
            UploadStage.DIAGNOSTICS -> "Permission denied while writing upload diagnostics."
            UploadStage.CLEANUP -> "Permission denied while cleaning up the temporary log archive."
            else -> "Permission denied while preparing or sending logs. Share logs instead."
        }
        UploadReason.BACKEND_UNAVAILABLE -> "The VPN service is unavailable. Try again, or share logs."
        UploadReason.CONFLICT -> "The configuration changed or log upload is unavailable. Share logs instead."
        UploadReason.TOO_LARGE -> "diagnostics archive exceeds upload size limit"
        UploadReason.INVALID_ARCHIVE -> "The VPN service rejected the diagnostic archive. Share logs instead."
        UploadReason.INTERRUPTED -> "Log upload was interrupted. Upload logs again."
        UploadReason.FAILED -> when (stage) {
            UploadStage.ARCHIVE -> "Could not prepare the diagnostic archive. Share logs instead."
            UploadStage.PREPARE -> "Could not prepare a log upload. Share logs instead."
            UploadStage.TRANSFER -> "Log upload didn't finish. Try again, or share logs."
            UploadStage.CLEANUP -> "Could not remove the temporary log archive."
            UploadStage.DIAGNOSTICS -> "Could not write upload diagnostics."
        }
    }

    init {
        require(if (reason == UploadReason.HTTP_STATUS) httpStatus != null && httpStatus in 100..599 else httpStatus == null)
    }

    companion object {
        val unknown = UploadIssue(UploadStage.TRANSFER)

        fun http(status: Int) = if (status in 100..599) {
            UploadIssue(UploadStage.TRANSFER, UploadReason.HTTP_STATUS, status)
        } else unknown

        fun refusal(code: String, message: String) = UploadIssue(UploadStage.PREPARE, when (code) {
            "CONFLICT" -> UploadReason.CONFLICT
            "NOT_CONFIGURED" -> UploadReason.NOT_CONFIGURED
            "PERMISSION_DENIED" -> UploadReason.PERMISSION
            "INVALID_ARGUMENT" -> if (message == "diagnostics archive exceeds upload size limit") {
                UploadReason.TOO_LARGE
            } else UploadReason.INVALID_ARCHIVE
            else -> UploadReason.FAILED
        })

        fun from(stage: UploadStage, failure: Throwable, forced: UploadReason? = null): UploadIssue {
            if (failure is UploadFailure) return failure.issue
            val chain = generateSequence(failure) { it.cause }.take(12).toList()
            val reason = forced ?: chain.firstNotNullOfOrNull { cause ->
                when (cause) {
                    is SocketTimeoutException -> UploadReason.TIMEOUT
                    is UnknownHostException -> UploadReason.DNS
                    is NoRouteToHostException -> UploadReason.UNREACHABLE
                    is SSLException -> UploadReason.TLS
                    is EOFException -> UploadReason.EOF
                    is CancellationException, is InterruptedException -> UploadReason.CANCELED
                    is SecurityException, is AccessDeniedException -> UploadReason.PERMISSION
                    is ErrnoException -> when (cause.errno) {
                        OsConstants.ECONNREFUSED -> UploadReason.REFUSED
                        OsConstants.ECONNRESET -> UploadReason.RESET
                        OsConstants.ENETUNREACH, OsConstants.EHOSTUNREACH -> UploadReason.UNREACHABLE
                        OsConstants.ENOSPC -> UploadReason.DISK_FULL
                        OsConstants.EROFS -> UploadReason.READ_ONLY
                        OsConstants.EIO -> UploadReason.IO
                        OsConstants.EACCES, OsConstants.EPERM -> UploadReason.PERMISSION
                        OsConstants.ETIMEDOUT -> UploadReason.TIMEOUT
                        else -> null
                    }
                    else -> null
                }
            } ?: when {
                chain.any { it is ConnectException } -> UploadReason.CONNECT
                chain.any { it is SocketException } -> UploadReason.SOCKET
                chain.any { it is InterruptedIOException } -> UploadReason.INTERRUPTED
                else -> UploadReason.FAILED
            }
            return UploadIssue(stage, reason).apply {
                diagnosticCause = chain.joinToString(" -> ") { cause ->
                    // Keep exception types and owned call sites. Never copy messages, file paths or URLs.
                    val type = cause.javaClass.simpleName.ifEmpty { "Throwable" }
                    val errno = if (cause is ErrnoException) " errno=${cause.errno}" else ""
                    val frame = cause.stackTrace.firstOrNull {
                        it.className.startsWith("com.dobby.nativebridge.") && it.lineNumber > 0
                    }
                    val site = frame?.let { " at ${it.className.substringAfterLast('.')}:${it.lineNumber}" }.orEmpty()
                    type + errno + site
                }
            }
        }
    }
}

internal class UploadFailure(val issue: UploadIssue, cause: Throwable? = null) : java.io.IOException(issue.message, cause)
