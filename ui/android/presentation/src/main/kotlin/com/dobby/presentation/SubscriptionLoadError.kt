package com.dobby.presentation

/** Formats the safe original shared by subscription error display and Copy. */
fun subscriptionLoadError(detail: String?, showingSavedProfiles: Boolean): String {
    val safeDetail = DiagnosticRedaction.redact(detail ?: "Subscription could not be loaded")
    val owner = if (showingSavedProfiles) " Showing profiles from the previously accepted subscription." else ""
    return "Could not load the subscription link: $safeDetail.$owner"
}
