package com.dobby.ui

import android.content.SharedPreferences
import com.dobby.nativebridge.UploadIssue
import com.dobby.nativebridge.UploadReason
import com.dobby.nativebridge.UploadStage
import java.util.UUID

/** Stores only the outcome needed across Activity recreation. */
internal class UploadNoticeStore(
    private val preferences: SharedPreferences,
    private val onWriteFailure: () -> Unit = {},
) {
    data class Result(
        val reference: String,
        val issue: UploadIssue?,
        val owner: LogDialogOwner?,
        val announced: Boolean,
    )

    fun clear() = commit { clear() }

    fun save(result: Result) = commit {
        clear()
        if (result.reference.isNotEmpty() || result.issue != null) {
            putInt("version", VERSION)
                .putString("reference", result.reference)
                .putString("owner_session", result.owner?.sessionId)
                .putString("owner_activation", result.owner?.activationId?.toString())
                .putBoolean("error_announced", result.announced)
            result.issue?.let { issue ->
                putString("stage", issue.stage.name).putString("reason", issue.reason.name)
                issue.httpStatus?.let { putInt("http_status", it) }
            }
        }
    }

    private fun commit(edit: SharedPreferences.Editor.() -> Unit) {
        val written = try {
            preferences.edit().apply(edit).commit()
        } catch (_: RuntimeException) {
            false
        }
        if (!written) onWriteFailure()
    }

    fun restore(): Result? {
        val fields = preferences.all
        if (fields.isEmpty()) return null
        val storedReference = (fields["reference"] as? String).orEmpty()
        val reference = storedReference.takeIf {
            runCatching { UUID.fromString(it) }.getOrNull()?.let { id ->
                id.version() == 7 && id.toString() == it
            } == true
        }.orEmpty()
        val version = fields["version"]
        val legacyError = (fields["error"] as? String)?.isNotEmpty() == true
        val hasIssue = "stage" in fields || "reason" in fields || "http_status" in fields
        val decoded = if (version == VERSION && hasIssue) runCatching {
            UploadIssue(
                UploadStage.valueOf(fields["stage"] as String),
                UploadReason.valueOf(fields["reason"] as String),
                fields["http_status"]?.let { it as Int },
            )
        }.getOrNull() else null
        val issue = when {
            version == null && !legacyError -> null
            version != VERSION -> UploadIssue.unknown
            hasIssue -> decoded ?: UploadIssue.unknown
            else -> null
        }
        val result = Result(reference, issue, LogDialogOwner.restore(
            fields["owner_session"] as? String, fields["owner_activation"] as? String,
        ), (fields["error_announced"] as? Boolean) ?: (issue != null))
        if (version != VERSION || "error" in fields || reference != storedReference || hasIssue && decoded == null) {
            save(result)
        }
        return result.takeIf { it.reference.isNotEmpty() || it.issue != null }
    }

    fun markAnnounced(reference: String, issue: UploadIssue?) {
        val saved = restore() ?: return
        if (saved.reference == reference && saved.issue == issue && !saved.announced) {
            preferences.edit().putBoolean("error_announced", true).apply()
        }
    }

    private companion object { const val VERSION = 1 }
}
