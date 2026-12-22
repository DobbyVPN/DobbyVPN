package com.dobby.presentation

import java.io.ByteArrayOutputStream
import java.io.IOException
import java.net.UnknownHostException
import javax.net.ssl.SSLHandshakeException
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The text table is mirrored by core/log/redact_test.go in the Go backend;
 * change both sides together so both record writers keep the same rules.
 */
class DiagnosticRedactionTest {
    @Test
    fun `text table redacts identifiers and preserves diagnostic text`() {
        val cases = listOf(
            "Loading subscription revision=104 source=https://example.test/sub?token=SYNTHETIC_SECRET&id=7" to
                "Loading subscription revision=104 source=[redacted]",
            "peer=2001:db8::" to "peer=[redacted]",
            "peer=fe80::1." to "peer=[redacted].",
            "peer=3fff::1" to "peer=[redacted]",
            "peer=[fe80::1]:443" to "peer=[redacted]:443",
            "loopback ::1" to "loopback [redacted]",
            "link-local fe80::1%eth0" to "link-local [redacted]",
            "[fe80::1%eth0]:443" to "[redacted]:443",
            "tcp:10.20.30.40:443" to "tcp:[redacted]:443",
            "server=tunnel.example.net:443" to "server=[redacted]:443",
            "server=tunnel.example.xn--p1ai:443" to "server=[redacted]:443",
            "server=tunnel.example.XN--P1AI:443" to "server=[redacted]:443",
            "mac=aa:bb:cc:dd:ee:ff" to "mac=[redacted]",
            "lookup customer-token.Com: no such host (DNS_ERROR)" to
                "lookup [redacted]: no such host (DNS_ERROR)",
            "TLS x509: certificate is valid for cert-secret.Org, not customer-token.Com (TLS_ERROR)" to
                "TLS x509: certificate is valid for [redacted], not [redacted] (TLS_ERROR)",
            "server=customer-token.COM:443" to "server=[redacted]:443",
            "net.OpError: lookup customer-token.Com: no such host (DNS_ERROR)" to
                "net.OpError: lookup [redacted]: no such host (DNS_ERROR)",
            "net.Error java.lang.Exception pkg.IOError" to "net.Error java.lang.Exception pkg.IOError",
            "net.OpError: dial tcp: connection refused" to "net.OpError: dial tcp: connection refused",
            "java.net.UnknownHostException" to "java.net.UnknownHostException",
            "java.io.IOException" to "java.io.IOException",
            "javax.net.ssl.SSLHandshakeException" to "javax.net.ssl.SSLHandshakeException",
            "12:30:45" to "12:30:45",
            "ratio 1:2:3" to "ratio 1:2:3",
            "version 1.26.10" to "version 1.26.10",
            "duration=1.5s" to "duration=1.5s",
            "config.json" to "[redacted]",
            "phase=connect generation=2 session=abc123" to "phase=connect generation=2 session=abc123",
            "mapped ::ffff:192.168.0.1" to "mapped [redacted]",
            "fe80::1%wlan0." to "[redacted].",
            "::ffff:192.168.0.1" to "[redacted]",
            "prefixfe80::1" to "prefixfe80::1",
            "fe80::1suffix" to "fe80::1suffix",
            "fe80::1%" to "[redacted]%",
            "a%fe80::1" to "a%[redacted]",
            """{"message":"https://example.test/sub?id=1\u0026token=SYNTHETIC_SECRET""" to
                """{"message":"[redacted]""",
            """{"message":"https:\/\/example.test\/sub?token=SYNTHETIC_SECRET""" to
                """{"message":"[redacted]""",
            "123+https://x" to "123+[redacted]",
            "a:/https://x" to "a:/[redacted]",
            "https://" to "https://",
            "🧦 до https://user:pass@unicode.invalid/path?secret=1 после dns.invalid。" to
                "🧦 до [redacted] после [redacted]。",
            "https://x\u00A0tail" to "[redacted]",
            "https://x tail" to "[redacted] tail",
            "https://x\\ tail" to "[redacted]",
            "https://x\ntail" to "[redacted]\ntail",
            "https://x\r\ntail" to "[redacted]\r\ntail",
            "https://x\"tail" to "[redacted]\"tail",
            "https://x\\" to "[redacted]\\",
            "[:]" to "[redacted]",
            "[:::]" to "[redacted]",
            "[[fe80::1]]" to "[[redacted]]",
            "[abcd]" to "[abcd]",
        )
        for ((input, expected) in cases) {
            assertEquals(input, expected, DiagnosticRedaction.redact(input))
        }
    }

    @Test
    fun `record redaction preserves envelope duplicates formatting and untouched bytes`() {
        val input = """{"timestamp":"2026-10-04T10:00:01Z","schema":"dobby.log/v1","event":"test.projection","category":"session.connect","build":{"version":"1.2.3.4"},"message":"first https://example.test/private?token=SYNTHETIC_SECRET","message":"second customer-token.Com","nested":["peer fe80::1",{"ip":"10.20.30.40"}],"count":1.2300}"""
        val expected = """{"timestamp":"2026-10-04T10:00:01Z","schema":"dobby.log/v1","event":"test.projection","category":"session.connect","build":{"version":"1.2.3.4"},"message":"first [redacted]","message":"second [redacted]","nested":["peer [redacted]",{"ip":"[redacted]"}],"count":1.2300}"""
        val output = ByteArrayOutputStream()
        val bytes = input.toByteArray(Charsets.UTF_8)
        DiagnosticExportRedaction.writeRecord(bytes, 0, bytes.size, output)
        assertEquals(expected, output.toString("UTF-8"))
        assertArrayEquals(
            """["[redacted]","safe"]""".toByteArray(Charsets.UTF_8),
            redactRecord("""["https://example.test/x?token=SYNTHETIC_SECRET","safe"]""".toByteArray()),
        )
        val safeInvalid = byteArrayOf(0xFF.toByte(), 0xFE.toByte(), 0x41, 0x42, 0xFD.toByte(), 0xFC.toByte())
        assertArrayEquals(safeInvalid, redactRecord(safeInvalid))
    }

    @Test
    fun `record framing preserves delimiters and flushes final unterminated record`() {
        val first = """{"message":"first https://example.test/private?token=SYNTHETIC_SECRET"}"""
        val firstExpected = """{"message":"first [redacted]"}"""
        val escaped = """{"message":"https:\/\/example.test\/sub?token=SYNTHETIC_SECRET\u0026id=7","safe":"ok"}"""
        val escapedExpected = """{"message":"[redacted]","safe":"ok"}"""
        val malformed = "{\"message\":\"https://example.test/private?token=SYNTHETIC_SECRET\""
        val malformedExpected = "{\"message\":\"[redacted]\""
        val validNext = """{"message":"customer-token.Com"}"""
        val validNextExpected = """{"message":"[redacted]"}"""
        val invalid = byteArrayOf(0xFF.toByte(), 0xFE.toByte()) +
            " https://example.test/private?token=SYNTHETIC_SECRET ".toByteArray() +
            byteArrayOf(0xFD.toByte(), 0xFC.toByte())
        val invalidExpected = byteArrayOf(0xFF.toByte(), 0xFE.toByte()) +
            " [redacted] ".toByteArray() +
            byteArrayOf(0xFD.toByte(), 0xFC.toByte())
        val tail = "raw-final https://example.test/private?token=SYNTHETIC_SECRET"
        val tailExpected = "raw-final [redacted]"
        val input = ByteArrayOutputStream().apply {
            write((first + "\r\n").toByteArray())
            write("\r\n".toByteArray())
            write((escaped + "\n").toByteArray())
            write((malformed + "\n").toByteArray())
            write((validNext + "\r\n").toByteArray())
            write(invalid)
            write("\r\n".toByteArray())
            write(tail.toByteArray())
        }.toByteArray()
        val expected = ByteArrayOutputStream().apply {
            write((firstExpected + "\r\n").toByteArray())
            write("\r\n".toByteArray())
            write((escapedExpected + "\n").toByteArray())
            write((malformedExpected + "\n").toByteArray())
            write((validNextExpected + "\r\n").toByteArray())
            write(invalidExpected)
            write("\r\n".toByteArray())
            write(tailExpected.toByteArray())
        }.toByteArray()
        val output = ByteArrayOutputStream()
        val redactor = DiagnosticRecordRedactor(output)
        var offset = 0
        while (offset < input.size) {
            val count = minOf(7, input.size - offset)
            redactor.write(input, offset, count)
            offset += count
        }
        redactor.finish()
        assertArrayEquals(expected, output.toByteArray())
        val canceled = DiagnosticRecordRedactor(ByteArrayOutputStream()) { throw IOException("fixture cancellation") }
        val failure = runCatching { canceled.write("safe\n".toByteArray(), 0, 5) }.exceptionOrNull()
        assertTrue(failure is IOException && failure.message == "fixture cancellation")
    }

    @Test
    fun `long token redaction stays linear beside dotted identifiers`() {
        val input = "go_app_logs.jsonl-0:" + "x".repeat(131_000) + ":END-0"
        assertArrayEquals(input.toByteArray(), redactRecord(input.toByteArray()))
    }

    @Test
    fun `long URLs remain stack-safe in direct and record redaction`() {
        for (length in listOf(2_000, 8_192)) {
            val url = "https://example.test/" + "z".repeat(length)
            assertEquals("[redacted]", DiagnosticRedaction.redact(url))
            val raw = "prefix=$url suffix"
            assertEquals("prefix=[redacted] suffix", DiagnosticRedaction.redact(raw))
            assertArrayEquals("prefix=[redacted] suffix".toByteArray(), redactRecord(raw.toByteArray()))
            val json = """{"event":"test.large","message":"$url","count":1.2300}"""
            val expected = """{"event":"test.large","message":"[redacted]","count":1.2300}"""
            assertArrayEquals(expected.toByteArray(), redactRecord(json.toByteArray()))
        }
        val escapedSlash = """https:\/\/example.test\/""" + "z".repeat(8_192)
        assertEquals("[redacted]", DiagnosticRedaction.redact(escapedSlash))
        assertArrayEquals("[redacted]".toByteArray(), redactRecord(escapedSlash.toByteArray()))
        val escapedQuote = "https://example.test/" + "z".repeat(2_000) + "\\\"tail"
        assertEquals("[redacted]", DiagnosticRedaction.redact(escapedQuote))
        assertArrayEquals("[redacted]".toByteArray(), redactRecord(escapedQuote.toByteArray()))
    }

    @Test(timeout = 5_000)
    fun `long hexadecimal runs stay bounded and preserve neighboring addresses`() {
        val hex = "hex=" + "a".repeat(32_000) + ":END-0"
        assertEquals(hex, DiagnosticRedaction.redact(hex))
        assertArrayEquals(hex.toByteArray(), redactRecord(hex.toByteArray()))
        val json = """{"message":"$hex"}"""
        assertArrayEquals(json.toByteArray(), redactRecord(json.toByteArray()))
        val near = "$hex peer=fe80::1."
        val nearExpected = "$hex peer=[redacted]."
        assertEquals(nearExpected, DiagnosticRedaction.redact(near))
        assertArrayEquals(nearExpected.toByteArray(), redactRecord(near.toByteArray()))
        val nearJson = """{"message":"$near"}"""
        val nearJsonExpected = """{"message":"$hex peer=[redacted]."}"""
        assertArrayEquals(nearJsonExpected.toByteArray(), redactRecord(nearJson.toByteArray()))
    }

    @Test(timeout = 5_000)
    fun `long bracketed candidates stay bounded and preserve neighboring addresses`() {
        val bracket = "[" + ":".repeat(32_000) + "END"
        assertEquals(bracket, DiagnosticRedaction.redact(bracket))
        assertArrayEquals(bracket.toByteArray(), redactRecord(bracket.toByteArray()))
        assertArrayEquals(jsonMessage(bracket).toByteArray(), redactRecord(jsonMessage(bracket).toByteArray()))

        val near = "$bracket peer=[fe80::1%eth0]:443"
        val nearExpected = "$bracket peer=[redacted]:443"
        assertEquals(nearExpected, DiagnosticRedaction.redact(near))
        assertArrayEquals(nearExpected.toByteArray(), redactRecord(near.toByteArray()))
        assertArrayEquals(jsonMessage(nearExpected).toByteArray(), redactRecord(jsonMessage(near).toByteArray()))

        val closed = "[" + ":".repeat(32_000) + "]"
        assertEquals("[redacted]", DiagnosticRedaction.redact(closed))
        assertArrayEquals("[redacted]".toByteArray(), redactRecord(closed.toByteArray()))
        assertArrayEquals(jsonMessage("[redacted]").toByteArray(), redactRecord(jsonMessage(closed).toByteArray()))

        val longZone = "[fe80::1%" + "z".repeat(32_000) + "]:443"
        assertEquals("[redacted]:443", DiagnosticRedaction.redact(longZone))
        assertArrayEquals("[redacted]:443".toByteArray(), redactRecord(longZone.toByteArray()))
        assertArrayEquals(jsonMessage("[redacted]:443").toByteArray(), redactRecord(jsonMessage(longZone).toByteArray()))

        val smallCases = listOf(
            "[:]" to "[redacted]",
            "[:::]" to "[redacted]",
            "[[fe80::1]]" to "[[redacted]]",
            "[abcd]" to "[abcd]",
        )
        for ((input, expected) in smallCases) {
            assertEquals(input, expected, DiagnosticRedaction.redact(input))
            assertArrayEquals(expected.toByteArray(), redactRecord(input.toByteArray()))
        }
    }

    @Test(timeout = 5_000)
    fun `failing URL schemes stay bounded and successful controls redact`() {
        val failed = "a".repeat(32_000) + ":/"
        assertEquals(failed, DiagnosticRedaction.redact(failed))
        assertArrayEquals(failed.toByteArray(), redactRecord(failed.toByteArray()))
        assertArrayEquals(jsonMessage(failed).toByteArray(), redactRecord(jsonMessage(failed).toByteArray()))

        val near = "$failed peer=fe80::1."
        val nearExpected = "$failed peer=[redacted]."
        assertEquals(nearExpected, DiagnosticRedaction.redact(near))
        assertArrayEquals(nearExpected.toByteArray(), redactRecord(near.toByteArray()))
        assertArrayEquals(jsonMessage(nearExpected).toByteArray(), redactRecord(jsonMessage(near).toByteArray()))

        val successful = "a".repeat(32_000) + "://x"
        assertEquals("[redacted]", DiagnosticRedaction.redact(successful))
        assertArrayEquals("[redacted]".toByteArray(), redactRecord(successful.toByteArray()))
        assertArrayEquals(jsonMessage("[redacted]").toByteArray(), redactRecord(jsonMessage(successful).toByteArray()))

        val escapedSlash = "a".repeat(32_000) + ":\\/\\/x"
        assertEquals("[redacted]", DiagnosticRedaction.redact(escapedSlash))
        assertArrayEquals("[redacted]".toByteArray(), redactRecord(escapedSlash.toByteArray()))
        assertArrayEquals(jsonMessage("[redacted]").toByteArray(), redactRecord(jsonMessage(escapedSlash).toByteArray()))
    }

    @Test
    fun `record framing keeps complete large records across the read boundary`() {
        val prefix = "{\"message\":\""
        val pad = "p".repeat(65_535 - prefix.toByteArray().size)
        val tail = "z".repeat(1_100_000)
        val big = prefix + pad + "λ https://example.test/private?token=SYNTHETIC_SECRET " + tail + "\"}"
        val bigExpected = prefix + pad + "λ [redacted] " + tail + "\"}"
        val finalJSON = """{"event":"test.final","message":"final https://example.test/private?token=SYNTHETIC_SECRET"}"""
        val finalExpected = """{"event":"test.final","message":"final [redacted]"}"""
        val input = (big + "\n" + finalJSON).toByteArray()
        val expected = (bigExpected + "\n" + finalExpected).toByteArray()
        val output = ByteArrayOutputStream()
        val redactor = DiagnosticRecordRedactor(output)
        var offset = 0
        while (offset < input.size) {
            val count = minOf(65_536, input.size - offset)
            redactor.write(input, offset, count)
            offset += count
        }
        redactor.finish()
        assertArrayEquals(expected, output.toByteArray())
        assertTrue(output.size() > 1_100_000)
    }

    private fun redactRecord(bytes: ByteArray): ByteArray {
        val output = ByteArrayOutputStream()
        DiagnosticExportRedaction.writeRecord(bytes, 0, bytes.size, output)
        return output.toByteArray()
    }

    private fun jsonMessage(value: String): String {
        val escaped = value.replace("\\", "\\\\").replace("\"", "\\\"")
        return """{"message":"$escaped"}"""
    }

    @Test
    fun `failure keeps its type and frames and redacts its message`() {
        val failure = UnknownHostException(
            "cannot resolve https://example.test/sub?token=SYNTHETIC_SECRET&id=7 at fe80::1",
        )
        failure.stackTrace = arrayOf(StackTraceElement("com.dobby.Example", "load", "Foo.kt", 156))

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.net.UnknownHostException"))
        assertTrue(detail, detail.contains("com.dobby.Example.load(Foo.kt:156)"))
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("example.test"))
        assertFalse(detail, detail.contains("fe80::1"))
        assertTrue("original message must stay intact", failure.message.orEmpty().contains("SYNTHETIC_SECRET"))
    }

    @Test
    fun `nested failure redacts messages and keeps types and frames readable`() {
        val handshake = SSLHandshakeException("handshake with tunnel.example.xn--p1ai failed")
        handshake.stackTrace = arrayOf(
            StackTraceElement("com.dobby.ui.MainActivity\$load\$1", "invokeSuspend", "MainActivity.kt", 869),
        )
        val failure = IOException(
            "subscription https://example.test/sub?token=SYNTHETIC_SECRET&id=7 failed",
            handshake,
        )
        failure.stackTrace = arrayOf(
            StackTraceElement("com.dobby.ui.MainActivity\$load\$1", "invokeSuspend", "MainActivity.kt", 870),
        )

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.io.IOException: subscription [redacted] failed"))
        assertTrue(detail, detail.contains("com.dobby.ui.MainActivity\$load\$1.invokeSuspend(MainActivity.kt:870)"))
        assertTrue(
            detail,
            detail.contains("Caused by: javax.net.ssl.SSLHandshakeException: handshake with [redacted] failed"),
        )
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("example.test"))
        assertFalse(detail, detail.contains("xn--p1ai"))
        assertTrue("original message must stay intact", failure.message.orEmpty().contains("SYNTHETIC_SECRET"))
    }

    @Test
    fun `failure graph keeps causes suppressed references and cycles`() {
        val loop = IllegalArgumentException("loop")
        val cyclic = IllegalStateException("cycle", loop)
        loop.initCause(cyclic)
        val cause = IllegalStateException("peer fe80::1 unreachable")
        val suppressed = IllegalArgumentException("source https://example.test/x?token=SYNTHETIC_SECRET")
        val failure = RuntimeException("5fff::2 refused", cause)
        failure.stackTrace = arrayOf(StackTraceElement("com.dobby.Example", "run", "Example.kt", 42))
        failure.addSuppressed(suppressed)
        cause.addSuppressed(suppressed)
        failure.addSuppressed(cyclic)

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.lang.RuntimeException: [redacted] refused"))
        assertTrue(detail, detail.contains("com.dobby.Example.run(Example.kt:42)"))
        assertTrue(detail, detail.contains("Caused by: java.lang.IllegalStateException: peer [redacted] unreachable"))
        assertTrue(detail, detail.contains("Suppressed: java.lang.IllegalArgumentException: source [redacted]"))
        assertTrue(detail, detail.contains("CIRCULAR REFERENCE"))
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("fe80::1"))
        assertTrue("original cycle must stay intact", loop.cause === cyclic)
    }
}
