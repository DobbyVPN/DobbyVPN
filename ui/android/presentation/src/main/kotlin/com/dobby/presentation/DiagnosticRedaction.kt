package com.dobby.presentation

import java.util.IdentityHashMap

/**
 * Redacts network identifiers from Android diagnostic record text.
 *
 * Mirrors core/log/redact.go in the Go backend: subscription URLs, hostnames
 * and IP addresses render as [redacted] while ports, protocols, levels and
 * error kinds stay readable. Keep the rule order identical to the Go
 * implementation; the committed Go and Kotlin unit tables pin both sides.
 *
 * [redact] is for free text; [redactFailure] formats a throwable from its
 * structured parts so class names, file names and frames survive while message
 * text goes through the same text redactor.
 */
object DiagnosticRedaction {
    const val REDACTED = "[redacted]"

    private val urlPattern = Regex("""[A-Za-z][A-Za-z0-9+.\-]*://[^\s]+""")
    private val bracketIPv6 = Regex("""\[[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?\]""")
    private val ipv6Token = Regex("""[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?""")
    private val macAddress = Regex("""\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b""")
    private val dottedIpv4 = Regex("""\b\d{1,3}(?:\.\d{1,3}){3}\b""")
    private val dottedName = Regex("""[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+""")
    private val typeConvention = Regex("""^[A-Z]+[a-z][A-Za-z]*$""")
    private val lettersOnly = Regex("""^(?:[A-Za-z]{2,}|[Xx][Nn]--[A-Za-z0-9-]+)$""")

    private val credential = Regex("""(?i)(["']?(?:password|passwd|token|access_token|refresh_token|secret|authorization|private_key|privatekey|api_key|apikey)["']?\s*[:=]\s*)(?:Bearer\s+|Basic\s+)?(?:"(?:[^"\\]|\\.)*"|'[^']*'|[^\s,;]+)""")
    private val endpoint = Regex("""(?i)(\b(?:peer|server|host|hostname|address|endpoint)=)[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*(:[0-9]{1,5})?""")

    fun redact(text: String): String {
        var result = credential.replace(text, "\$1" + REDACTED)
        result = urlPattern.replace(result, REDACTED)
        result = bracketIPv6.replace(result, REDACTED)
        result = replaceAddressTokens(result)
        result = macAddress.replace(result, REDACTED)
        result = dottedIpv4.replace(result, REDACTED)
        result = dottedName.replace(result) { match ->
            val token = match.value
            val label = token.substringAfterLast('.')
            if (lettersOnly.matches(label) && !typeConvention.matches(label)) REDACTED else token
        }
        return endpoint.replace(result, "\$1" + REDACTED + "\$2")
    }

    /**
     * Returns the platform stack-trace text of a throwable graph where each
     * exception type and frame is preserved and only message text is redacted.
     * The original throwable is not modified. Shared references and cycles are
     * kept, so the printer still reports them.
     */
    fun redactFailure(failure: Throwable): String =
        sanitized(failure, IdentityHashMap()).stackTraceToString()

    private fun sanitized(original: Throwable, proxies: IdentityHashMap<Throwable, Throwable>): Throwable {
        proxies[original]?.let { return it }
        val proxy = SanitizedFailure(original.javaClass.name, original.message?.let(::redact))
        proxies[original] = proxy
        proxy.stackTrace = original.stackTrace
        original.cause?.let { cause ->
            val sanitizedCause = sanitized(cause, proxies)
            if (sanitizedCause !== proxy) proxy.initCause(sanitizedCause)
        }
        for (suppressed in original.suppressed) {
            val sanitizedSuppressed = sanitized(suppressed, proxies)
            if (sanitizedSuppressed !== proxy) proxy.addSuppressed(sanitizedSuppressed)
        }
        return proxy
    }

    private class SanitizedFailure(
        private val type: String,
        private val sanitizedMessage: String?,
    ) : Throwable(sanitizedMessage) {
        override fun toString(): String =
            if (sanitizedMessage.isNullOrEmpty()) type else "$type: $sanitizedMessage"
    }

    private fun replaceAddressTokens(text: String): String {
        var last = 0
        var changed = false
        val output = StringBuilder(text.length)
        for (match in ipv6Token.findAll(text)) {
            val start = match.range.first
            val end = match.range.last + 1
            if (start > 0 && isAddressByte(text[start - 1]) || end < text.length && isAddressByte(text[end])) continue
            val token = match.value
            val address = token.trimEnd('.')
            if (!isIpv6Address(address)) continue
            output.append(text, last, start)
                .append(REDACTED)
                .append(token, address.length, token.length)
            last = end
            changed = true
        }
        return if (!changed) text else output.append(text, last, text.length).toString()
    }

    private fun isAddressByte(value: Char): Boolean =
        value in '0'..'9' || value in 'a'..'z' || value in 'A'..'Z' ||
            value == ':' || value == '.' || value == '_' || value == '-'

    // A syntactic IPv6 check keeps the logger independent of name resolution;
    // InetAddress would block on a network lookup for invalid tokens.
    private fun isIpv6Address(token: String): Boolean {
        val address = token.substringBefore('%')
        if (token.contains('%') && !isZone(token.substringAfter('%'))) return false
        if (!address.contains(':')) return false
        val compressed = address.contains("::")
        if (compressed && address.split("::").size != 2) return false
        val groups = address.split(':')
        var total = 0
        var empties = 0
        for ((index, group) in groups.withIndex()) {
            if (group.isEmpty()) {
                empties++
                continue
            }
            if (group.contains('.')) {
                if (index != groups.lastIndex || !isIpv4Tail(group)) return false
                total += 2
            } else {
                if (group.length > 4 || group.any { !it.isHexDigit() }) return false
                total++
            }
        }
        if (!compressed) return total == 8 && empties == 0
        val expectedEmpties = if (address.startsWith("::") || address.endsWith("::")) 2 else 1
        return empties == expectedEmpties && total < 8
    }

    private fun isZone(zone: String): Boolean =
        zone.isNotEmpty() && zone.all { it in '0'..'9' || it in 'a'..'z' || it in 'A'..'Z' || it == '_' || it == '-' || it == '.' }

    private fun isIpv4Tail(group: String): Boolean {
        val octets = group.split('.')
        if (octets.size != 4) return false
        return octets.all { octet ->
            octet.isNotEmpty() && octet.length <= 3 && octet.all { it in '0'..'9' } &&
                (octet.length == 1 || octet[0] != '0') && octet.toInt() <= 255
        }
    }

    private fun Char.isHexDigit(): Boolean = this in '0'..'9' || this in 'a'..'f' || this in 'A'..'F'
}
