package com.dobby.presentation

import java.net.URI

/** A field projection only: never use this value for subscription ownership or loading. */
fun subscriptionSourceDisplay(source: String): String {
    val text = source.trim()
    if (text.isEmpty()) return ""
    val uri = runCatching { URI(text) }.getOrNull() ?: return "…"
    val host = uri.host
    if (!uri.isAbsolute || !uri.scheme.equals("https", ignoreCase = true) || host.isNullOrEmpty()) return "…"
    val visibleHost = if (host.contains(':')) "[${host.removePrefix("[").removeSuffix("]")}]" else host
    return visibleHost + (if (uri.port >= 0) ":${uri.port}" else "") + "/…"
}
