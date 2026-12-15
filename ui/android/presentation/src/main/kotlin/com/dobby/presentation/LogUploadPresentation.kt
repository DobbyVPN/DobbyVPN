package com.dobby.presentation

data class LogUploadPresentation(val available: Boolean, val uploading: Boolean) {
    val visible get() = available || uploading
    val canStart get() = available && !uploading
    val title get() = if (uploading) "Uploading…" else "Upload"
    val accessibleName get() = if (uploading) "Uploading logs" else "Upload logs"
}
