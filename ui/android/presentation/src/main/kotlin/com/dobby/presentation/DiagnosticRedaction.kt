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

    private val macAddress = Regex("""\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b""")
    private val dottedIpv4 = Regex("""\b\d{1,3}(?:\.\d{1,3}){3}\b""")

    fun redact(text: String): String {
        var result = if (text.contains(":/") || text.contains(":\\/")) {
            replaceURLs(text)
        } else {
            text
        }
        result = replaceBracketedAddresses(result)
        result = replaceAddressTokens(result)
        result = macAddress.replace(result, REDACTED)
        result = dottedIpv4.replace(result, REDACTED)
        return replaceDottedNames(result)
    }

    private fun replaceURLs(text: String): String {
        var output: StringBuilder? = null
        var last = 0
        var index = 0
        while (index < text.length) {
            if (!isUrlSchemeChar(text[index])) {
                index++
                continue
            }
            var firstLetter = -1
            while (index < text.length && isUrlSchemeChar(text[index])) {
                val value = text[index]
                if (firstLetter < 0 && (value in 'A'..'Z' || value in 'a'..'z')) firstLetter = index
                index++
            }
            val runEnd = index
            if (firstLetter < 0 || runEnd >= text.length || text[runEnd] != ':') continue
            var bodyStart = runEnd + 1
            var valid = true
            repeat(2) {
                if (valid && bodyStart < text.length && text[bodyStart] == '\\') bodyStart++
                if (valid && bodyStart < text.length && text[bodyStart] == '/') {
                    bodyStart++
                } else {
                    valid = false
                }
            }
            if (!valid) {
                index = runEnd + 1
                continue
            }
            var bodyEnd = bodyStart
            while (bodyEnd < text.length) {
                val value = text[bodyEnd]
                if (value == '\\') {
                    if (bodyEnd + 1 >= text.length) break
                    val escaped = text[bodyEnd + 1]
                    if (escaped == '\r' || escaped == '\n') break
                    bodyEnd += 2
                    continue
                }
                if (isUrlBodyWhitespace(value) || value == '"') break
                bodyEnd++
            }
            if (bodyEnd == bodyStart) {
                index = runEnd + 1
                continue
            }
            val builder = output ?: StringBuilder(text.length).also { output = it }
            builder.append(text, last, firstLetter)
                .append(REDACTED)
            last = bodyEnd
            index = bodyEnd
        }
        return output?.append(text, last, text.length)?.toString() ?: text
    }

    private fun replaceBracketedAddresses(text: String): String {
        var output: StringBuilder? = null
        var last = 0
        var index = 0
        while (index < text.length) {
            if (text[index] != '[') {
                index++
                continue
            }
            val start = index
            var candidateEnd = index + 1
            var colons = 0
            while (candidateEnd < text.length && isIpv6CandidateChar(text[candidateEnd])) {
                if (text[candidateEnd] == ':') colons++
                candidateEnd++
            }
            var valid = colons > 0
            if (valid && candidateEnd < text.length && text[candidateEnd] == '%') {
                var zoneEnd = candidateEnd + 1
                while (zoneEnd < text.length && isAddressByte(text[zoneEnd]) && text[zoneEnd] != ':') zoneEnd++
                if (zoneEnd > candidateEnd + 1) {
                    candidateEnd = zoneEnd
                } else {
                    valid = false
                }
            }
            if (valid && candidateEnd < text.length && text[candidateEnd] == ']') {
                val end = candidateEnd + 1
                val builder = output ?: StringBuilder(text.length).also { output = it }
                builder.append(text, last, start).append(REDACTED)
                last = end
                index = end
                continue
            }
            index = candidateEnd
        }
        return output?.append(text, last, text.length)?.toString() ?: text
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

    private fun replaceDottedNames(text: String): String {
        if (!text.contains('.')) return text
        val output = StringBuilder(text.length)
        var index = 0
        while (index < text.length) {
            if (!isLabelChar(text[index])) {
                output.append(text[index])
                index++
                continue
            }
            val start = index
            while (index < text.length && isLabelChar(text[index])) index++
            var matchedDot = false
            var lastLabelStart = start
            while (index + 1 < text.length && text[index] == '.' && isLabelChar(text[index + 1])) {
                matchedDot = true
                index++
                lastLabelStart = index
                while (index < text.length && isLabelChar(text[index])) index++
            }
            if (!matchedDot) {
                output.append(text, start, index)
                continue
            }
            if (isLettersOnly(text, lastLabelStart, index) && !isTypeConvention(text, lastLabelStart, index)) {
                output.append(REDACTED)
            } else {
                output.append(text, start, index)
            }
        }
        return output.toString()
    }

    private fun isLabelChar(value: Char): Boolean =
        value in 'A'..'Z' || value in 'a'..'z' || value in '0'..'9' || value == '-'

    private fun isUrlSchemeChar(value: Char): Boolean =
        isLabelChar(value) || value == '+' || value == '.'

    private fun isUrlBodyWhitespace(value: Char): Boolean =
        value == ' ' || value == '\t' || value == '\n' || value == '\r' ||
            value == '\u000B' || value == '\u000C'

    private fun isLettersOnly(text: String, start: Int, end: Int): Boolean {
        val length = end - start
        if (length >= 2 && (start until end).all { text[it] in 'A'..'Z' || text[it] in 'a'..'z' }) return true
        if (length >= 5 &&
            (text[start] == 'X' || text[start] == 'x') &&
            (text[start + 1] == 'N' || text[start + 1] == 'n') &&
            text[start + 2] == '-' && text[start + 3] == '-') {
            return (start + 4 until end).all {
                text[it] in 'A'..'Z' || text[it] in 'a'..'z' || text[it] in '0'..'9' || text[it] == '-'
            }
        }
        return false
    }

    private fun isTypeConvention(text: String, start: Int, end: Int): Boolean {
        val length = end - start
        val suffix = when {
            length >= 5 && text.regionMatches(end - 5, "Error", 0, 5) -> 5
            length >= 9 && text.regionMatches(end - 9, "Exception", 0, 9) -> 9
            else -> return false
        }
        val prefixEnd = end - suffix
        if (prefixEnd == start) return true
        if (text[start] !in 'A'..'Z') return false
        for (index in start + 1 until prefixEnd) {
            if (text[index] !in 'A'..'Z' && text[index] !in 'a'..'z') return false
        }
        return true
    }

    private fun replaceAddressTokens(text: String): String {
        var output: StringBuilder? = null
        var last = 0
        var index = 0
        while (index < text.length) {
            if (!isIpv6CandidateChar(text[index])) {
                index++
                continue
            }
            val start = index
            var colons = 0
            while (index < text.length && isIpv6CandidateChar(text[index])) {
                if (text[index] == ':') colons++
                index++
            }
            if (colons < 2) continue
            var end = index
            if (end < text.length && text[end] == '%') {
                var zoneEnd = end + 1
                while (zoneEnd < text.length && isAddressByte(text[zoneEnd]) && text[zoneEnd] != ':') zoneEnd++
                if (zoneEnd > end + 1) {
                    end = zoneEnd
                    index = zoneEnd
                }
            }
            if (start > 0 && isAddressByte(text[start - 1]) ||
                end < text.length && isAddressByte(text[end])) continue
            val token = text.substring(start, end)
            val address = token.trimEnd('.')
            if (!isIpv6Address(address)) continue
            val builder = output ?: StringBuilder(text.length).also { output = it }
            builder.append(text, last, start)
                .append(REDACTED)
                .append(token, address.length, token.length)
            last = end
        }
        return output?.append(text, last, text.length)?.toString() ?: text
    }

    private fun isAddressByte(value: Char): Boolean =
        value in '0'..'9' || value in 'a'..'z' || value in 'A'..'Z' ||
            value == ':' || value == '.' || value == '_' || value == '-'

    private fun isIpv6CandidateChar(value: Char): Boolean =
        value.isHexDigit() || value == ':' || value == '.'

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
