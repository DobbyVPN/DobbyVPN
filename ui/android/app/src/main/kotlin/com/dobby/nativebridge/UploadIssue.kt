package com.dobby.nativebridge

import java.io.InterruptedIOException
import java.net.SocketTimeoutException
import java.nio.file.AccessDeniedException
import java.util.concurrent.CancellationException
import javax.net.ssl.SSLException

internal enum class UploadStage { ARCHIVE, PREPARE, TRANSFER, CLEANUP, DIAGNOSTICS }

internal enum class UploadReason {
    FAILED, CANCELED, TIMEOUT, TLS, HTTP_STATUS, PERMISSION,
    BACKEND_UNAVAILABLE, CONFLICT, TOO_LARGE, INVALID_ARCHIVE, INTERRUPTED,
}

/** A diagnostic projection. Its fields can be logged, shown, and persisted. */
internal data class UploadIssue(
    val stage: UploadStage,
    val reason: UploadReason = UploadReason.FAILED,
    val httpStatus: Int? = null,
) {
    val message: String get() = when (reason) {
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
            "NOT_CONFIGURED" -> UploadReason.BACKEND_UNAVAILABLE
            "PERMISSION_DENIED" -> UploadReason.PERMISSION
            "INVALID_ARGUMENT" -> if (message == "diagnostics archive exceeds upload size limit") {
                UploadReason.TOO_LARGE
            } else UploadReason.INVALID_ARCHIVE
            else -> UploadReason.FAILED
        })

        fun from(stage: UploadStage, failure: Throwable): UploadIssue =
            if (failure is UploadFailure) failure.issue else UploadIssue(stage, when (failure) {
                is SocketTimeoutException -> UploadReason.TIMEOUT
                is CancellationException, is InterruptedException, is InterruptedIOException -> UploadReason.CANCELED
                is SSLException -> UploadReason.TLS
                is SecurityException, is AccessDeniedException -> UploadReason.PERMISSION
                else -> UploadReason.FAILED
            })
    }
}

internal class UploadFailure(val issue: UploadIssue, cause: Throwable? = null) : java.io.IOException(issue.message, cause)
