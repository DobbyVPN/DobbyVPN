package com.dobby.presentation

data class LogUploadPresentation(val available: Boolean, val uploading: Boolean) {
    val visible get() = available || uploading
    val canStart get() = available && !uploading
    val title get() = if (uploading) "Uploading…" else "Send to the provider"
    val accessibleName get() = if (uploading) "Uploading logs" else "Send logs to the provider"
}

/** One instance per upload. Only the focused error text exposes diagnostic details. */
class UploadAnnouncements(
    private var announcedReference: String = "",
    announcedError: Boolean = false,
    private val restoredCleanupError: Boolean = false,
) {
    var errorAnnounced = announcedError
        private set

    fun take(reference: String, hasError: Boolean, unobscured: Boolean): String? {
        if (!unobscured) return null
        val success = reference.isNotEmpty() && reference != announcedReference
        val failure = hasError && !errorAnnounced
        if (success) announcedReference = reference
        if (failure) errorAnnounced = true
        return when {
            success && failure -> "Logs uploaded $reference. Upload archive cleanup failed."
            success -> "Logs uploaded $reference"
            failure && restoredCleanupError -> "Upload archive cleanup failed."
            failure -> "Log upload failed."
            else -> null
        }
    }
}

/** A short viewport can scroll the fixed rows and footer as one stack while a notice is shown. */
fun scrollableLogStackHeight(
    viewport: Float,
    fixedRows: Float,
    uploadNoticeMinimum: Float,
    subscriptionNotice: Float,
): Float? {
    val minimum = fixedRows + subscriptionNotice
    return minimum.takeIf { viewport < it && (uploadNoticeMinimum > 0 || subscriptionNotice > 0) }
}
