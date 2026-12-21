package com.dobby.presentation

import java.io.ByteArrayOutputStream
import java.io.OutputStream

/**
 * Lossless record-level redaction for native diagnostic archives.
 *
 * Valid UTF-8 JSON is scanned without decoding it into a map, so duplicate
 * properties, number spelling and untouched record bytes survive. Root
 * envelope values stay readable. Malformed JSON and raw stderr use the shared
 * text redactor; invalid UTF-8 uses a reversible one-byte mapping.
 */
object DiagnosticExportRedaction {
    private val envelopeKeys = setOf("schema", "event", "category", "build")
    private class InvalidRecord : RuntimeException(null, null, false, false)
    private val invalid = InvalidRecord()

    fun writeRecord(bytes: ByteArray, offset: Int, length: Int, output: OutputStream) {
        if (length <= 0) return
        if (!validUtf8(bytes, offset, length)) {
            writeRaw(bytes, offset, length, Charsets.ISO_8859_1, output)
            return
        }
        val edits = JsonScanner(bytes, offset, offset + length).scan()
        if (edits == null) {
            writeRaw(bytes, offset, length, Charsets.UTF_8, output)
            return
        }
        if (edits.isEmpty()) {
            output.write(bytes, offset, length)
            return
        }
        var cursor = offset
        for (edit in edits) {
            if (edit.start > cursor) output.write(bytes, cursor, edit.start - cursor)
            output.write(edit.replacement)
            cursor = edit.end
        }
        if (cursor < offset + length) output.write(bytes, cursor, offset + length - cursor)
    }

    private fun writeRaw(
        bytes: ByteArray,
        offset: Int,
        length: Int,
        charset: java.nio.charset.Charset,
        output: OutputStream,
    ) {
        val text = String(bytes, offset, length, charset)
        val redacted = redactText(text)
        if (redacted == text) output.write(bytes, offset, length)
        else output.write(redacted.toByteArray(charset))
    }

    // Avoid backtracking a large whitespace-free tail through the token
    // patterns. No pattern spans unescaped whitespace, so segments have the
    // same matches as whole-text redaction. Trigger characters keep segments
    // without any possible match on the direct copy path.
    private fun redactText(text: String): String {
        if (text.length < 4096) return DiagnosticRedaction.redact(text)
        val output = StringBuilder(text.length)
        var segmentStart = 0
        var index = 0
        while (index < text.length) {
            val value = text[index]
            val previous = if (index > 0) text[index - 1] else '\u0000'
            val split = when (value) {
                '\n', '\r' -> true
                ' ', '\t', '\u000B', '\u000C' -> previous != '\\'
                else -> false
            }
            if (split) {
                appendSegment(output, text, segmentStart, index)
                output.append(value)
                segmentStart = index + 1
            }
            index++
        }
        appendSegment(output, text, segmentStart, text.length)
        return output.toString()
    }

    private fun appendSegment(output: StringBuilder, text: String, start: Int, end: Int) {
        if (start >= end) return
        var needsScan = false
        for (index in start until end) {
            when (text[index]) {
                ':', '.', '[' -> {
                    needsScan = true
                    break
                }
            }
        }
        if (needsScan) output.append(DiagnosticRedaction.redact(text.substring(start, end)))
        else output.append(text, start, end)
    }

    private fun validUtf8(bytes: ByteArray, offset: Int, length: Int): Boolean {
        val end = offset + length
        var index = offset
        fun continuation(at: Int): Boolean {
            if (at >= end) return false
            val value = bytes[at].toInt() and 0xFF
            return value in 0x80..0xBF
        }
        while (index < end) {
            val first = bytes[index].toInt() and 0xFF
            when {
                first <= 0x7F -> index++
                first in 0xC2..0xDF -> {
                    if (!continuation(index + 1)) return false
                    index += 2
                }
                first == 0xE0 -> {
                    if (index + 2 >= end) return false
                    val second = bytes[index + 1].toInt() and 0xFF
                    if (second !in 0xA0..0xBF || !continuation(index + 2)) return false
                    index += 3
                }
                first in 0xE1..0xEC || first in 0xEE..0xEF -> {
                    if (!continuation(index + 1) || !continuation(index + 2)) return false
                    index += 3
                }
                first == 0xED -> {
                    if (index + 2 >= end) return false
                    val second = bytes[index + 1].toInt() and 0xFF
                    if (second !in 0x80..0x9F || !continuation(index + 2)) return false
                    index += 3
                }
                first == 0xF0 -> {
                    if (index + 3 >= end) return false
                    val second = bytes[index + 1].toInt() and 0xFF
                    if (second !in 0x90..0xBF || !continuation(index + 2) || !continuation(index + 3)) return false
                    index += 4
                }
                first in 0xF1..0xF3 -> {
                    if (!continuation(index + 1) || !continuation(index + 2) || !continuation(index + 3)) return false
                    index += 4
                }
                first == 0xF4 -> {
                    if (index + 3 >= end) return false
                    val second = bytes[index + 1].toInt() and 0xFF
                    if (second !in 0x80..0x8F || !continuation(index + 2) || !continuation(index + 3)) return false
                    index += 4
                }
                else -> return false
            }
        }
        return true
    }

    private data class Edit(val start: Int, val end: Int, val replacement: ByteArray)

    private enum class Phase {
        OBJECT_KEY_OR_END,
        OBJECT_KEY,
        OBJECT_COLON,
        OBJECT_VALUE,
        OBJECT_COMMA_OR_END,
        ARRAY_VALUE_OR_END,
        ARRAY_VALUE,
        ARRAY_COMMA_OR_END,
    }

    private class Frame(
        var phase: Phase,
        val suppress: Boolean,
        val root: Boolean,
        var key: String? = null,
    )

    private class JsonScanner(
        private val bytes: ByteArray,
        private val start: Int,
        private val end: Int,
    ) {
        private var index = start
        private val stack = ArrayList<Frame>()
        private val edits = ArrayList<Edit>()
        private var stringTokenStart = 0
        private var stringContentStart = 0
        private var stringContentEnd = 0

        fun scan(): MutableList<Edit>? {
            try {
                skipWhitespace()
                if (index >= end) return null
                parseValue(suppress = false, root = true)
                while (stack.isNotEmpty()) step()
                skipWhitespace()
                return if (index == end) edits else null
            } catch (_: InvalidRecord) {
                return null
            }
        }

        private fun step() {
            val frame = stack[stack.size - 1]
            when (frame.phase) {
                Phase.OBJECT_KEY_OR_END -> {
                    skipWhitespace()
                    if (peek() == '}'.code) {
                        index++
                        stack.removeAt(stack.size - 1)
                        return
                    }
                    frame.key = parseKey()
                    frame.phase = Phase.OBJECT_COLON
                }
                Phase.OBJECT_KEY -> {
                    frame.key = parseKey()
                    frame.phase = Phase.OBJECT_COLON
                }
                Phase.OBJECT_COLON -> {
                    skipWhitespace()
                    if (peek() != ':'.code) throw invalid
                    index++
                    frame.phase = Phase.OBJECT_VALUE
                }
                Phase.OBJECT_VALUE -> {
                    val key = frame.key
                    val suppress = frame.suppress || (frame.root && key in envelopeKeys)
                    frame.phase = Phase.OBJECT_COMMA_OR_END
                    frame.key = null
                    parseValue(suppress, root = false)
                }
                Phase.OBJECT_COMMA_OR_END -> {
                    skipWhitespace()
                    when (peek()) {
                        ','.code -> {
                            index++
                            frame.phase = Phase.OBJECT_KEY
                        }
                        '}'.code -> {
                            index++
                            stack.removeAt(stack.size - 1)
                        }
                        else -> throw invalid
                    }
                }
                Phase.ARRAY_VALUE_OR_END -> {
                    skipWhitespace()
                    if (peek() == ']'.code) {
                        index++
                        stack.removeAt(stack.size - 1)
                        return
                    }
                    frame.phase = Phase.ARRAY_COMMA_OR_END
                    parseValue(frame.suppress, root = false)
                }
                Phase.ARRAY_VALUE -> {
                    frame.phase = Phase.ARRAY_COMMA_OR_END
                    parseValue(frame.suppress, root = false)
                }
                Phase.ARRAY_COMMA_OR_END -> {
                    skipWhitespace()
                    when (peek()) {
                        ','.code -> {
                            index++
                            frame.phase = Phase.ARRAY_VALUE
                        }
                        ']'.code -> {
                            index++
                            stack.removeAt(stack.size - 1)
                        }
                        else -> throw invalid
                    }
                }
            }
        }

        private fun parseValue(suppress: Boolean, root: Boolean) {
            skipWhitespace()
            if (index >= end) throw invalid
            when (byteAt(index)) {
                '{'.code -> {
                    index++
                    stack.add(Frame(Phase.OBJECT_KEY_OR_END, suppress, root))
                }
                '['.code -> {
                    index++
                    stack.add(Frame(Phase.ARRAY_VALUE_OR_END, suppress, root = false))
                }
                '"'.code -> parseStringValue(suppress)
                't'.code -> expectLiteral(true)
                'f'.code -> expectLiteral(false)
                'n'.code -> expectNull()
                '-'.code, in '0'.code..'9'.code -> parseNumber()
                else -> throw invalid
            }
        }

        private fun parseKey(): String {
            skipWhitespace()
            if (peek() != '"'.code) throw invalid
            scanString()
            return decodeString(stringContentStart, stringContentEnd)
        }

        private fun parseStringValue(suppress: Boolean) {
            scanString()
            val tokenStart = stringTokenStart
            val contentStart = stringContentStart
            val contentEnd = stringContentEnd
            val tokenEnd = index
            if (suppress) return
            val decoded = decodeString(contentStart, contentEnd)
            val redacted = redactText(decoded)
            if (redacted == decoded) return
            edits.add(Edit(tokenStart, tokenEnd, encodeString(redacted)))
        }

        private fun scanString() {
            if (peek() != '"'.code) throw invalid
            stringTokenStart = index
            index++
            stringContentStart = index
            while (index < end) {
                val value = byteAt(index)
                when {
                    value == '"'.code -> {
                        stringContentEnd = index
                        index++
                        return
                    }
                    value == '\\'.code -> {
                        index++
                        if (index >= end) throw invalid
                        when (byteAt(index)) {
                            '"'.code, '\\'.code, '/'.code, 'b'.code, 'f'.code, 'n'.code, 'r'.code, 't'.code -> index++
                            'u'.code -> {
                                index++
                                val unit = readHex4()
                                when {
                                    unit in 0xD800..0xDBFF -> {
                                        if (index + 1 >= end || byteAt(index) != '\\'.code || byteAt(index + 1) != 'u'.code) {
                                            throw invalid
                                        }
                                        index += 2
                                        val low = readHex4()
                                        if (low !in 0xDC00..0xDFFF) throw invalid
                                    }
                                    unit in 0xDC00..0xDFFF -> throw invalid
                                }
                            }
                            else -> throw invalid
                        }
                    }
                    value < 0x20 -> throw invalid
                    else -> index++
                }
            }
            throw invalid
        }

        private fun readHex4(): Int {
            if (index + 4 > end) throw invalid
            var value = 0
            repeat(4) {
                val digit = when (val b = byteAt(index)) {
                    in '0'.code..'9'.code -> b - '0'.code
                    in 'a'.code..'f'.code -> b - 'a'.code + 10
                    in 'A'.code..'F'.code -> b - 'A'.code + 10
                    else -> throw invalid
                }
                value = (value shl 4) or digit
                index++
            }
            return value
        }

        private fun decodeString(start: Int, endExclusive: Int): String {
            val raw = String(bytes, start, endExclusive - start, Charsets.UTF_8)
            val output = StringBuilder(raw.length)
            var cursor = 0
            while (cursor < raw.length) {
                val value = raw[cursor++]
                if (value != '\\') {
                    output.append(value)
                    continue
                }
                if (cursor >= raw.length) throw invalid
                when (val escape = raw[cursor++]) {
                    '"' -> output.append('"')
                    '\\' -> output.append('\\')
                    '/' -> output.append('/')
                    'b' -> output.append('\b')
                    'f' -> output.append('\u000C')
                    'n' -> output.append('\n')
                    'r' -> output.append('\r')
                    't' -> output.append('\t')
                    'u' -> {
                        if (cursor + 4 > raw.length) throw invalid
                        val unit = raw.substring(cursor, cursor + 4).toInt(16).toChar()
                        cursor += 4
                        if (unit in '\uD800'..'\uDBFF') {
                            if (cursor + 6 > raw.length || raw[cursor] != '\\' || raw[cursor + 1] != 'u') throw invalid
                            val low = raw.substring(cursor + 2, cursor + 6).toInt(16).toChar()
                            if (low !in '\uDC00'..'\uDFFF') throw invalid
                            cursor += 6
                            output.append(unit).append(low)
                        } else if (unit in '\uDC00'..'\uDFFF') {
                            throw invalid
                        } else {
                            output.append(unit)
                        }
                    }
                    else -> throw invalid
                }
            }
            return output.toString()
        }

        private fun encodeString(text: String): ByteArray {
            val output = StringBuilder(text.length + 16)
            output.append('"')
            for (value in text) {
                when (value) {
                    '"' -> output.append("\\\"")
                    '\\' -> output.append("\\\\")
                    '\b' -> output.append("\\b")
                    '\u000C' -> output.append("\\f")
                    '\n' -> output.append("\\n")
                    '\r' -> output.append("\\r")
                    '\t' -> output.append("\\t")
                    else -> {
                        if (value < ' ') {
                            output.append("\\u")
                            output.append(value.code.toString(16).padStart(4, '0'))
                        } else {
                            output.append(value)
                        }
                    }
                }
            }
            output.append('"')
            return output.toString().toByteArray(Charsets.UTF_8)
        }

        private fun parseNumber() {
            if (peek() == '-'.code) index++
            if (index >= end) throw invalid
            when (byteAt(index)) {
                '0'.code -> {
                    index++
                    if (index < end && byteAt(index) in '0'.code..'9'.code) throw invalid
                }
                in '1'.code..'9'.code -> {
                    index++
                    while (index < end && byteAt(index) in '0'.code..'9'.code) index++
                }
                else -> throw invalid
            }
            if (index < end && byteAt(index) == '.'.code) {
                index++
                if (index >= end || byteAt(index) !in '0'.code..'9'.code) throw invalid
                while (index < end && byteAt(index) in '0'.code..'9'.code) index++
            }
            if (index < end && (byteAt(index) == 'e'.code || byteAt(index) == 'E'.code)) {
                index++
                if (index < end && (byteAt(index) == '+'.code || byteAt(index) == '-'.code)) index++
                if (index >= end || byteAt(index) !in '0'.code..'9'.code) throw invalid
                while (index < end && byteAt(index) in '0'.code..'9'.code) index++
            }
        }

        private fun expectLiteral(value: Boolean) {
            val literal = if (value) "true" else "false"
            if (index + literal.length > end) throw invalid
            for (expected in literal) {
                if (byteAt(index++) != expected.code) throw invalid
            }
        }

        private fun expectNull() {
            if (index + 4 > end) throw invalid
            for (expected in "null") {
                if (byteAt(index++) != expected.code) throw invalid
            }
        }

        private fun skipWhitespace() {
            while (index < end) {
                when (byteAt(index)) {
                    0x20, 0x09, 0x0A, 0x0D -> index++
                    else -> return
                }
            }
        }

        private fun peek(): Int = if (index < end) byteAt(index) else -1

        private fun byteAt(position: Int): Int = bytes[position].toInt() and 0xFF
    }
}

/** Frames one captured input into complete historical records without a global buffer. */
class DiagnosticRecordRedactor(
    private val output: OutputStream,
    private val checkCancellation: () -> Unit = {},
) {
    private val pending = ByteArrayOutputStream()

    fun write(bytes: ByteArray, offset: Int, length: Int) {
        if (length <= 0) return
        val end = offset + length
        var start = offset
        var index = offset
        while (index < end) {
            if (bytes[index] != '\n'.code.toByte()) {
                index++
                continue
            }
            checkCancellation()
            if (pending.size() == 0) {
                emit(bytes, start, index - start)
            } else {
                pending.write(bytes, start, index - start)
                val record = pending.toByteArray()
                pending.reset()
                emit(record, 0, record.size)
            }
            start = index + 1
            index++
        }
        if (start < end) pending.write(bytes, start, end - start)
    }

    fun finish() {
        if (pending.size() == 0) return
        checkCancellation()
        val record = pending.toByteArray()
        pending.reset()
        DiagnosticExportRedaction.writeRecord(record, 0, record.size, output)
    }

    private fun emit(bytes: ByteArray, offset: Int, length: Int) {
        val crlf = length > 0 && bytes[offset + length - 1] == '\r'.code.toByte()
        DiagnosticExportRedaction.writeRecord(bytes, offset, if (crlf) length - 1 else length, output)
        if (crlf) {
            output.write('\r'.code)
            output.write('\n'.code)
        } else {
            output.write('\n'.code)
        }
    }
}
