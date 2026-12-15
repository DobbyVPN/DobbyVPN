package com.dobby.presentation

import java.net.URI

object SubscriptionSourcePresentation {
    fun masked(source: String): String {
        if (source.isBlank()) return ""
        if (source.any { it.isISOControl() }) return "…"
        val uri = runCatching { URI(source) }.getOrNull() ?: return "…"
        if (!uri.scheme.equals("https", ignoreCase = true) || uri.isOpaque) return "…"
        val host = uri.host?.takeIf { it.isNotEmpty() } ?: return "…"
        if (uri.port < -1 || uri.port > 65535) return "…"
        val authority = if (host.contains(':') && !host.startsWith('[')) "[$host]" else host
        val port = if (uri.port != -1 && uri.port != 443) ":${uri.port}" else ""
        return "$authority$port/…"
    }
}
